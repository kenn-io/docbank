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
	const odt = "application/vnd.oasis.opendocument.text"
	run := func(t *testing.T, formats ...document.RenditionFormatCapability) []processing.LocalTextSkipped {
		t.Helper()
		saved := "previous"
		fixture := processing.NewLocalTextLimitFixture(t, &saved, "", formats...)
		text := strings.Repeat("a", fixture.Limit+1)
		add := func(name, mime string, entries ...[2]string) {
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
			fixture.StoreFile(name, source.Bytes(), mime)
		}
		add("report.docx", docx,
			[2]string{"[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/word/document.xml" ContentType="` + docx + `.main+xml"/></Types>`},
			[2]string{"word/document.xml", `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>` + text + `</w:t></w:r></w:p></w:body></w:document>`})
		add("notes.odt", odt,
			[2]string{"mimetype", odt},
			[2]string{"META-INF/manifest.xml", `<manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0"/>`},
			[2]string{"content.xml", `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"><office:body><office:text><text:p>` + text + `</text:p></office:text></office:body></office:document-content>`})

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
				{Path: "/notes.odt", Code: "document_chars_exceeded"},
				{Path: "/report.docx", Code: "document_chars_exceeded"},
			}, run(t,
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

func TestWriteLocalTextResultNamesUnconvertedFiles(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	require.NoError(t, processing.WriteLocalTextResult(&output, "Switched to the embedding server.",
		[]processing.LocalTextSkipped{{Path: "/docs/field.markdown", Code: "unsupported_input"},
			{Path: "/docs/scan.pdf", Code: "operator_required"},
			{Path: "/docs/call.mp3", Code: "provider_task_failed"},
			{Path: "/docs/long.pdf", Code: "document_chars_exceeded"}}))
	require.Equal(t, "Switched to the embedding server.\nNot converted: /docs/field.markdown (unsupported input)\n"+
		"Not converted: /docs/scan.pdf (Docbank couldn't finish converting this file and won't send it again; check the daemon log, then add a re-exported copy to convert it)\n"+
		"Not converted: /docs/call.mp3 (the worker couldn't process this file; check the worker's backend key and make sure Docling is running; if you change the key, restart the worker with the same job storage directory; then run setup again)\n"+
		"Not converted: /docs/long.pdf (the text is longer than this profile's character limit; raise max_document_chars (audio and video must also fit max_transcript_chars), then run docbank daemon restart; if it prints fingerprints, copy them into the rendition profile it names and repeat until it starts; then run `docbank processing build` on this file with that profile, `--plan-fingerprint` from `docbank processing plan`, and `--consent`)\n", output.String())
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
