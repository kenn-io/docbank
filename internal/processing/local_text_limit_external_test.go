package processing_test

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

func TestLocalTextSetupListsOfficeFilesOverCharacterLimit(t *testing.T) {
	t.Parallel()
	const docx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	const pptx = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	const odt = "application/vnd.oasis.opendocument.text"
	run := func(t *testing.T, formats ...document.RenditionFormatCapability) []processing.LocalTextSkipped {
		t.Helper()
		saved := "previous"
		fixture := processing.NewLocalTextLimitFixture(t, &saved, "", formats...)
		text := strings.Repeat("a", fixture.Limit+1)
		archive := func(entries ...[2]string) []byte {
			t.Helper()
			var source bytes.Buffer
			writer := zip.NewWriter(&source)
			for _, entry := range entries {
				file, err := writer.CreateHeader(&zip.FileHeader{Name: entry[0], Method: zip.Store})
				require.NoError(t, err)
				_, err = file.Write([]byte(entry[1]))
				require.NoError(t, err)
			}
			require.NoError(t, writer.Close())
			return source.Bytes()
		}
		add := func(name, mime string, source []byte) {
			t.Helper()
			node := fixture.StoreFile(name, source, mime)
			if len(formats) != 0 {
				selector := processing.Selector{Profile: "pdf", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
				service := fixture.Setup.Service
				plan, err := service.Plan(t.Context(), selector)
				require.NoError(t, err)
				require.Equal(t, "document_chars_exceeded", plan.RenditionIneligibleReason)
				require.Equal(t, fixture.Limit+1, plan.FailureCharacters)
				require.Equal(t, fixture.Limit, plan.FailureCharacterLimit)
				_, err = service.Start(t.Context(), processing.StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
				var failed *store.RenditionJobFailedError
				require.ErrorAs(t, err, &failed)
				require.Equal(t, fixture.Limit+1, failed.Characters)
				require.Equal(t, fixture.Limit, failed.CharacterLimit)
			}
		}
		report := archive(
			[2]string{"[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/word/document.xml" ContentType="` + docx + `.main+xml"/></Types>`},
			[2]string{"word/document.xml", `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>` + text + `</w:t></w:r></w:p></w:body></w:document>`})
		add("report.docx", docx, report)
		add("deck.pptx", pptx, archive(
			[2]string{"[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/ppt/presentation.xml" ContentType="` + pptx + `.main+xml"/></Types>`},
			[2]string{"ppt/presentation.xml", `<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"/>`},
			[2]string{"ppt/embeddings/report.docx", string(report)}))
		add("notes.odt", odt, archive(
			[2]string{"mimetype", odt},
			[2]string{"META-INF/manifest.xml", `<manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0"/>`},
			[2]string{"content.xml", `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"><office:body><office:text><text:p>` + text + `</text:p></office:text></office:body></office:document-content>`}))

		setup := fixture.Setup
		plan, err := setup.Plan(t.Context(), "local")
		require.NoError(t, err)
		applied, err := setup.Apply(t.Context(), "local", plan.Fingerprint)
		require.NoError(t, err)
		require.Equal(t, "pdf", saved)
		require.Zero(t, *fixture.Calls)
		return applied.Skipped
	}
	t.Run("supported", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			require.Equal(t, []processing.LocalTextSkipped{
				{Path: "/deck.pptx", Code: "document_chars_exceeded", FailureCharacters: 100_001, FailureCharacterLimit: 100_000},
				{Path: "/notes.odt", Code: "document_chars_exceeded", FailureCharacters: 100_001, FailureCharacterLimit: 100_000},
				{Path: "/report.docx", Code: "document_chars_exceeded", FailureCharacters: 100_001, FailureCharacterLimit: 100_000},
			}, run(t,
				document.RenditionFormatCapability{MediaFamily: "presentation", MediaType: pptx, InputKind: document.RenditionInputOriginalFile},
				document.RenditionFormatCapability{MediaFamily: "word", MediaType: docx, InputKind: document.RenditionInputOriginalFile},
				document.RenditionFormatCapability{MediaFamily: "word", MediaType: odt, InputKind: document.RenditionInputOriginalFile},
			))
		})
	})
	t.Run("PDF only", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			require.Empty(t, run(t))
		})
	})
}

func TestStartReportsDocumentCharacterLimit(t *testing.T) {
	t.Parallel()
	fixture := processing.NewLocalTextLimitFixture(t, new(string), strings.Repeat("x", 100_001))
	node := fixture.StoreFile("large.pdf", mediatest.PDF(), "application/pdf")
	service := fixture.Setup.Service
	selector := processing.Selector{Profile: "pdf", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = service.Start(t.Context(), processing.StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	var failed *store.RenditionJobFailedError
	require.ErrorAs(t, err, &failed)
	require.Equal(t, 100_001, failed.Characters)
	require.Equal(t, 100_000, failed.CharacterLimit)
}
