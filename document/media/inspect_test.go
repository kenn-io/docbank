package media_test

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image/color"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/media/mediatest"
)

func TestInspectBindsFiniteTextToPolicyAndSource(t *testing.T) {
	t.Parallel()
	data := []byte("alpha\nbeta\n")
	policy := inspectionPolicy(data, "notes.txt", "text/plain")
	record := mustInspect(t, bytes.NewReader(data), policy)
	require.True(t, record.Eligible)
	assert.Equal(t, "text", record.MediaFamily)
	assert.Equal(t, "text/plain", record.MediaType)
	assert.Equal(t, int64(2), record.Measurements.TextLines)
	assert.Equal(t, int64(11), record.Measurements.Characters)
	assert.Equal(t, sha256Hex(data), record.SourceSHA256)
	assert.NotEmpty(t, record.PolicyFingerprint)
	assert.NotEmpty(t, record.Checksum)
	require.NoError(t, media.ValidateCapabilityRecord(record))

	mutated := record
	mutated.Measurements.TextLines++
	require.ErrorContains(t, media.ValidateCapabilityRecord(mutated), "checksum")

	// Decoding never restores local authority, including over a record that
	// already held it: the bytes described afterwards are the decoded ones.
	foreign := []byte("gamma\n")
	other := mustInspect(t, bytes.NewReader(foreign),
		inspectionPolicy(foreign, "other.txt", "text/plain"))
	transferred, err := json.Marshal(other, json.Deterministic(true))
	require.NoError(t, err)
	overwritten := record
	require.NoError(t, json.Unmarshal(transferred, &overwritten))
	_, retained := overwritten.InspectionPolicy()
	assert.False(t, retained, "decoding must not carry local upload authority")
	assert.Equal(t, other.SourceSHA256, overwritten.SourceSHA256)

	encoded, err := json.Marshal(record, json.Deterministic(true))
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"max_text_lines":1000`)
	var decoded media.CapabilityRecord
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	assert.Equal(t, policy, decoded.Policy)
	require.NoError(t, media.ValidateCapabilityRecord(decoded))
	_, local := decoded.InspectionPolicy()
	assert.False(t, local, "a portable record must not recreate local upload authority")
}

func TestInspectTextReadability(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, file, mediaType, content string
		reason                         media.CapabilityReason
	}{
		{"whitespace", "notes.txt", "text/plain", " \t\r\n\u2003", media.CapabilityReasonNoReadableText},
		{"blank reStructuredText", "notes.rst", "text/x-rst", " \n", media.CapabilityReasonNoReadableText},
		{"bell", "notes.txt", "text/plain", "\a", media.CapabilityReasonNoReadableText},
		{"bell with final CR", "notes.txt", "text/plain", "\a\r", media.CapabilityReasonNoReadableText},
		{"heading sentinel", "notes.txt", "text/plain", "\ue000", media.CapabilityReasonNoReadableText},
		{"comment", "notes.md", "text/markdown", "<!-- comment -->", media.CapabilityReasonNoReadableText},
		{"thematic break", "notes.md", "text/markdown", "---", media.CapabilityReasonNoReadableText},
		{"empty heading", "notes.md", "text/markdown", "#   ", media.CapabilityReasonNoReadableText},
		{"empty link", "notes.md", "text/markdown", "[](https://example.com)", media.CapabilityReasonNoReadableText},
		{"Markdown control", "notes.md", "text/markdown", "\a\n", media.CapabilityReasonNoReadableText},
		{"empty literal", "notes.md", "text/markdown", "```text\n\n```", media.CapabilityReasonNoReadableText},
		{"link definition", "notes.md", "text/markdown", "[label]:\n/target", media.CapabilityReasonNoReadableText},
		{"link definition across 4 KiB", "notes.md", "text/markdown", strings.Repeat("\n", 4087) + "[label]:\n/target", media.CapabilityReasonNoReadableText},
		{"prose", "notes.md", "text/markdown", "Résumé", media.CapabilityReasonEligible},
		{"heading", "notes.md", "text/markdown", "# Book\n\nChapter one", media.CapabilityReasonEligible},
		{"heading after breaks", "notes.md", "text/markdown", "\ufeff\n--- \r\n\n---\n######  東京", media.CapabilityReasonEligible},
		{"breaks without text", "notes.md", "text/markdown", "---\n\n---\n######  ", media.CapabilityReasonNoReadableText},
		{"literal tags", "notes.txt", "text/plain", "<div></div>", media.CapabilityReasonEligible},
		{"empty element", "data.xml", "application/xml", "<a/>", media.CapabilityReasonEligible},
		{"CSV field", "data.csv", "text/csv", "---", media.CapabilityReasonEligible},
		{"literal newline", "notes.txt", "text/plain", "\a\n", media.CapabilityReasonEligible},
		{"literal CRLF", "notes.txt", "text/plain", "\a\r\n", media.CapabilityReasonEligible},
		{"literal tab", "notes.txt", "text/plain", "\a\t", media.CapabilityReasonEligible},
		{"literal spaces", "notes.md", "text/markdown", "```text\n   \n```", media.CapabilityReasonEligible},
		{"indented code", "notes.md", "text/markdown", "    <!-- comment -->", media.CapabilityReasonEligible},
		{"visible text", "notes.md", "text/markdown", "<!-- comment -->\n# Title", media.CapabilityReasonEligible},
		{"XML with byte order mark", "data.xml", "application/xml", "\ufeff<a>value</a>", media.CapabilityReasonEligible},
		{"blank YAML", "data.yaml", "application/yaml", " \n", media.CapabilityReasonMalformed},
	} {
		t.Run(test.name, func(t *testing.T) {
			policy := inspectionPolicy([]byte(test.content), test.file, test.mediaType)
			policy.MaxTextLines = 5_000
			record := mustInspect(t, strings.NewReader(test.content), policy)
			require.Equal(t, test.reason, record.Reason)
			require.NoError(t, media.ValidateCapabilityRecord(record))
		})
	}
}

func TestInspectRejectsDeclaredSourceMismatchAndExcessiveUnits(t *testing.T) {
	t.Parallel()
	data := []byte("alpha\nbeta\n")
	policy := inspectionPolicy(data, "notes.txt", "text/plain")
	policy.ExpectedSHA256 = strings.Repeat("0", 64)
	_, err := media.InspectCapability(t.Context(), bytes.NewReader(data), policy)
	require.ErrorContains(t, err, "SHA-256")

	policy = inspectionPolicy(data, "notes.txt", "text/plain")
	policy.MaxTextLines = 1
	record := mustInspect(t, bytes.NewReader(data), policy)
	assert.False(t, record.Eligible)
	assert.Equal(t, media.CapabilityReasonSemanticUnits, record.Reason)

	jsonl := []byte("{\"a\":1}\n{\"b\":2}\n")
	policy = inspectionPolicy(jsonl, "records.jsonl", "application/x-ndjson")
	policy.MaxRecords = 1
	record = mustInspect(t, bytes.NewReader(jsonl), policy)
	assert.False(t, record.Eligible)
	assert.Equal(t, int64(2), record.Measurements.Records)
	assert.Equal(t, media.CapabilityReasonSemanticUnits, record.Reason)
}

func TestInspectBoundsZIPContainers(t *testing.T) {
	t.Parallel()
	emptyZIP := zipBytes(t, nil)

	tests := []struct {
		name   string
		data   []byte
		policy func([]byte) media.InspectionPolicy
		reason media.CapabilityReason
	}{
		{
			name: "aggregate expansion",
			data: zipBytes(t, validPPTXEntries(zipEntry{name: "slides/one.xml", body: strings.Repeat("x", 32)})),
			policy: func(data []byte) media.InspectionPolicy {
				p := inspectionPolicy(data, "deck.pptx", "application/vnd.openxmlformats-officedocument.presentationml.presentation")
				p.MaxExpandedBytes = 16
				return p
			},
			reason: media.CapabilityReasonExpandedBytes,
		},
		{
			name: "nested archive",
			data: zipBytes(t, validPPTXEntries(zipEntry{name: "nested.zip", body: "PK\x03\x04nested"})),
			policy: func(data []byte) media.InspectionPolicy {
				return inspectionPolicy(data, "deck.pptx", "application/vnd.openxmlformats-officedocument.presentationml.presentation")
			},
			reason: media.CapabilityReasonNestedContainer,
		},
		{
			name: "empty nested archive with neutral filename",
			data: zipBytes(t, validPPTXEntries(zipEntry{name: "payload.bin", body: string(emptyZIP)})),
			policy: func(data []byte) media.InspectionPolicy {
				return inspectionPolicy(data, "deck.pptx", "application/vnd.openxmlformats-officedocument.presentationml.presentation")
			},
			reason: media.CapabilityReasonNestedContainer,
		},
		{
			name: "external relationship",
			data: zipBytes(t, validPPTXEntries(zipEntry{name: "_rels/.rels", body: `<Relationships><Relationship TargetMode="External" Target="https://example.invalid"/></Relationships>`})),
			policy: func(data []byte) media.InspectionPolicy {
				return inspectionPolicy(data, "deck.pptx", "application/vnd.openxmlformats-officedocument.presentationml.presentation")
			},
			reason: media.CapabilityReasonExternalReference,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			record := mustInspect(t, bytes.NewReader(tt.data), tt.policy(tt.data))
			assert.False(t, record.Eligible)
			assert.Equal(t, tt.reason, record.Reason)
			if tt.reason == media.CapabilityReasonNestedContainer {
				assert.Equal(t, int64(2), record.Measurements.NestingDepth)
			}
		})
	}
}

func TestInspectOfficeEmbeddings(t *testing.T) {
	t.Parallel()
	const pptx = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	const docx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	const odp = "application/vnd.oasis.opendocument.presentation"
	const part = "ppt/embeddings/data.xlsx"
	word := []zipEntry{
		{"[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/word/document.xml" ContentType="` + docx + `.main+xml"/></Types>`},
		{"word/document.xml", `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>ABC</w:t></w:r></w:p></w:body></w:document>`},
	}
	longWord := []zipEntry{word[0], {"word/document.xml", strings.Replace(word[1].body, "ABC", strings.Repeat("A", 100_001), 1)}}
	slide := zipEntry{"ppt/slides/slide1.xml", `<sld xmlns="http://schemas.openxmlformats.org/presentationml/2006/main"/>`}
	deck := zipBytes(t, validPPTXEntries(slide))
	sheet := zipEntry{"xl/worksheets/sheet1.xml", `<worksheet><sheetData><row><c><v>7</v></c></row></sheetData></worksheet>`}
	book := string(zipBytes(t, validXLSXEntries(sheet)))
	linked := zipBytes(t, validXLSXEntries(sheet, zipEntry{"xl/externalLinks/_rels/externalLink1.xml.rels",
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/externalLinkPath" TargetMode="External" Target="file:///rates.xlsx"/></Relationships>`}))
	nested := zipBytes(t, validXLSXEntries(zipEntry{"xl/embeddings/more.xlsx", book}))
	presentation := []zipEntry{
		{"mimetype", odp},
		{"META-INF/manifest.xml", `<manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0"/>`},
		{"content.xml", `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:d="urn:oasis:names:tc:opendocument:xmlns:drawing:1.0"><office:body><office:presentation><d:page/></office:presentation></office:body></office:document-content>`},
		{part, book},
	}

	for _, tc := range []struct {
		name, filename, mime string
		entries              []zipEntry
		reason               media.CapabilityReason
		depth                int64
	}{
		{"deck chart", "deck.pptx", pptx, validPPTXEntries(zipEntry{part, book}), media.CapabilityReasonEligible, 1},
		{"embedded Word over 100000 characters", "deck.pptx", pptx, validPPTXEntries(zipEntry{"ppt/embeddings/report.docx", string(zipBytes(t, longWord))}), media.CapabilityReasonNestedContainer, 2},
		{"embedded deck", "deck.pptx", pptx, validPPTXEntries(zipEntry{"ppt/embeddings/deck.pptx", string(deck)}), media.CapabilityReasonNestedContainer, 2},
		{"Word chart", "report.docx", docx, append(word, zipEntry{"word/embeddings/data.xlsx", book}), media.CapabilityReasonEligible, 1},
		{"linked workbook", "deck.pptx", pptx, validPPTXEntries(zipEntry{part, string(linked)}), media.CapabilityReasonOfficeExternalReference, 1},
		{"nested workbook", "deck.pptx", pptx, validPPTXEntries(zipEntry{part, string(nested)}), media.CapabilityReasonNestedContainer, 2},
		{"wrong format", "deck.pptx", pptx, validPPTXEntries(zipEntry{part, string(zipBytes(t, word))}), media.CapabilityReasonMalformed, 1},
		{"OpenDocument", "deck.odp", odp, presentation, media.CapabilityReasonNestedContainer, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := zipBytes(t, tc.entries)
			policy := inspectionPolicy(data, tc.filename, tc.mime)
			record := mustInspect(t, bytes.NewReader(data), policy)
			require.Equal(t, tc.reason, record.Reason)
			require.Equal(t, tc.depth, record.Measurements.NestingDepth)
			require.Equal(t, tc.reason == media.CapabilityReasonEligible, record.Eligible)
			if tc.reason == media.CapabilityReasonOfficeExternalReference {
				policy.AllowOfficeExternalReferences = true
				approved := mustInspect(t, bytes.NewReader(data), policy)
				require.True(t, approved.Eligible, approved.Reason)
			}
		})
	}

	t.Run("shared archive limits", func(t *testing.T) {
		large := strings.Repeat("a", 4096)
		workbook := validXLSXEntries(zipEntry{"xl/media/data.bin", large})
		body := string(zipBytes(t, workbook))
		deck := validPPTXEntries(zipEntry{part, body}, zipEntry{"ppt/embeddings/more.xlsx", body})
		data := zipBytes(t, deck)
		policy := inspectionPolicy(data, "deck.pptx", pptx)
		policy.MaxEntries = int64(len(deck) + 2*len(workbook))
		record := mustInspect(t, bytes.NewReader(data), policy)
		require.True(t, record.Eligible, record.Reason)
		require.Equal(t, policy.MaxEntries, record.Measurements.Entries)
		require.Equal(t, int64(len(large)), record.Measurements.MaxEntryBytes)

		policy.MaxEntries--
		require.Equal(t, media.CapabilityReasonEntryCount, mustInspect(t, bytes.NewReader(data), policy).Reason)

		// Allow the outer entries and the expanded contents of just one workbook.
		policy = inspectionPolicy(data, "deck.pptx", pptx)
		policy.MaxExpandedBytes = 0
		for _, entry := range append(deck, workbook...) {
			policy.MaxExpandedBytes += int64(len(entry.body))
		}
		require.Equal(t, media.CapabilityReasonExpandedBytes, mustInspect(t, bytes.NewReader(data), policy).Reason)
	})

	t.Run("separate unit counts", func(t *testing.T) {
		data := zipBytes(t, validPPTXEntries(slide,
			zipEntry{part, book},
			zipEntry{"ppt/embeddings/more.xlsx", book},
		))
		policy := inspectionPolicy(data, "deck.pptx", pptx)
		policy.MaxSlides, policy.MaxSheets = 1, 1
		record := mustInspect(t, bytes.NewReader(data), policy)
		require.True(t, record.Eligible, record.Reason)
		require.Equal(t, int64(1), record.Measurements.Slides)
		require.Zero(t, record.Measurements.Sheets)
		require.Zero(t, record.Measurements.Cells)
		require.Zero(t, record.Measurements.TextLines)
		require.Zero(t, record.Measurements.Characters)
	})

	t.Run("embedded workbook over sheet limit", func(t *testing.T) {
		twoSheets := zipBytes(t, validXLSXEntries(sheet, zipEntry{"xl/worksheets/sheet2.xml", sheet.body}))
		data := zipBytes(t, validPPTXEntries(slide, zipEntry{part, string(twoSheets)}))
		policy := inspectionPolicy(data, "deck.pptx", pptx)
		policy.MaxSheets = 1
		require.Equal(t, media.CapabilityReasonSemanticUnits, mustInspect(t, bytes.NewReader(data), policy).Reason)
	})
}

func TestInspectOfficeRelationships(t *testing.T) {
	t.Parallel()
	const ns = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
	const click = `<a:hlinkClick r:id="rId1"/>`
	const web = "https://example.invalid/"
	for _, tc := range []struct {
		name, use, kind, target string
		review                  bool
	}{
		{"web link", click, "hyperlink", web, false},
		{"email link", click, "hyperlink", "mailto:info@example.invalid", false},
		{"linked image", `<a:blip r:link="rId1"/>`, "image", web, true},
		{"linked workbook", `<c:externalData xmlns:c="http://schemas.openxmlformats.org/drawingml/2006/chart" r:id="rId1"/>`, "package", web + "book.xlsx", true},
		{"file link", click, "hyperlink", "file:///example.xlsx", true},
		{"hover", `<a:hlinkHover r:id="rId1"/>`, "hyperlink", web, true},
		{"action", `<a:hlinkClick r:id="rId1" action="custom"/>`, "hyperlink", web, true},
		{"hover tooltip", `<a:hlinkHover r:id="rId1" tooltip="https://example.invalid/"/>`, "hyperlink", web, true},
		{"action tooltip", `<a:hlinkClick r:id="rId1" action="custom" tooltip="https://example.invalid/"/>`, "hyperlink", web, true},
		{"PowerPoint file action", `<a:hlinkClick r:id="rId1" action="ppaction://hlinkfile"/>`, "hyperlink", "file:///example.xlsx", true},
		{"PowerPoint program action", `<a:hlinkClick r:id="rId1" action="ppaction://program"/>`, "hyperlink", "file:///example.exe", true},
		{"external slide", `<a:hlinkClick r:id="rId1" action="ppaction://hlinksldjump"/>`, "slide", web, true},
		{"shared with resource", click + `<a:blip r:link="rId1"/>`, "hyperlink", web, true},
		{"unreferenced", "", "hyperlink", web, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := validPPTXEntries(
				zipEntry{"ppt/slides/slide1.xml", `<slide xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="` + ns + `">` + tc.use + `</slide>`},
				zipEntry{"ppt/slides/_rels/slide1.xml.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" TargetMode="External" Type="` + ns + "/" + tc.kind + `" Target="` + tc.target + `"/></Relationships>`},
			)
			data := zipBytes(t, entries)
			policy := inspectionPolicy(data, "deck.pptx", "application/vnd.openxmlformats-officedocument.presentationml.presentation")
			record := mustInspect(t, bytes.NewReader(data), policy)
			if !tc.review {
				require.True(t, record.Eligible, record.Reason)
				return
			}
			require.False(t, record.Eligible)
			require.Equal(t, media.CapabilityReasonOfficeExternalReference, record.Reason)
			policy.AllowOfficeExternalReferences = true
			approved := mustInspect(t, bytes.NewReader(data), policy)
			require.True(t, approved.Eligible, approved.Reason)
			require.Equal(t, int64(1), approved.Measurements.Slides)
			require.NotEqual(t, record.PolicyFingerprint, approved.PolicyFingerprint)
		})
	}
}

func TestInspectPowerPointNavigation(t *testing.T) {
	t.Parallel()
	const ns = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
	for _, action := range []string{"ppaction://hlinksldjump", "ppaction://hlinkshowjump?jump=nextslide", "ppaction://media", "ppaction://customshow?id=1", "ppaction://noaction", "ppaction://program", "ppaction://ole?verb=0"} {
		t.Run(action, func(t *testing.T) {
			entries := validPPTXEntries(
				zipEntry{"ppt/slides/slide1.xml", `<slide xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="` + ns + `"><a:graphicData uri="http://schemas.openxmlformats.org/drawingml/2006/table"/><a:hlinkClick r:id="r1" action="` + action + `"/></slide>`},
				zipEntry{"ppt/slides/slide2.xml", `<slide/>`},
				zipEntry{"ppt/slides/_rels/slide1.xml.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="r1" Type="` + ns + `/slide" Target="slide2.xml"/></Relationships>`},
			)
			data := zipBytes(t, entries)
			policy := inspectionPolicy(data, "deck.pptx", "application/vnd.openxmlformats-officedocument.presentationml.presentation")
			require.Equal(t, media.CapabilityReasonEligible, mustInspect(t, bytes.NewReader(data), policy).Reason)
		})
	}
}

func TestInspectPowerPointMetadata(t *testing.T) {
	t.Parallel()
	const mime = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	for _, ns := range []string{"http://schemas.openxmlformats.org/presentationml/2006/main", "http://purl.oclc.org/ooxml/presentationml/main"} {
		entries := validPPTXEntries(zipEntry{"ppt/slides/slide1.xml", `<p:sld xmlns:p="` + ns + `">
			<p:cSld><p:spTree><p:sp><p:nvSpPr><p:cNvPr id="1" name="https://example.invalid/"/></p:nvSpPr></p:sp></p:spTree></p:cSld>
		</p:sld>`})
		entries[1].body = `<p:presentation xmlns:p="` + ns + `"><p:extLst>
			<p:ext uri="http://schemas.microsoft.com/office/powerpoint/2010/main"/>
		</p:extLst></p:presentation>`
		data := zipBytes(t, entries)
		record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "deck.pptx", mime))
		require.True(t, record.Eligible, "%s: %s", ns, record.Reason)
		require.EqualValues(t, 1, record.Measurements.Slides)
	}
	for _, body := range []string{
		`<ext xmlns="urn:example" uri="https://example.invalid/"/>`,
		`<p:ext xmlns:f="urn:example" f:uri="https://example.invalid/"/>`,
		`<p:other uri="https://example.invalid/"/>`,
		`<p:ext uri="https://example.invalid/id"><img src="https://example.invalid/image.png"/></p:ext>`,
		`<p:cNvPr name="https://example.invalid/" src="https://example.invalid/image.png"/>`,
	} {
		entries := validPPTXEntries()
		entries[1].body = `<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"
			xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">` + body + `</p:presentation>`
		data := zipBytes(t, entries)
		policy := inspectionPolicy(data, "deck.pptx", mime)
		policy.AllowOfficeExternalReferences = true
		require.Equal(t, media.CapabilityReasonExternalReference, mustInspect(t, bytes.NewReader(data), policy).Reason, body)
	}
}

func TestInspectExcelThreadedCommentLinks(t *testing.T) {
	t.Parallel()
	const ns = "http://schemas.microsoft.com/office/spreadsheetml/2020/threadedcomments2"
	for _, tc := range []struct {
		link string
		want media.CapabilityReason
	}{
		{`<tc:hyperlink startIndex="0" length="4" url="https://example.invalid/"/>`, media.CapabilityReasonEligible},
		{`<tc:hyperlink url="  https://example.invalid/  "/>`, media.CapabilityReasonEligible},
		{`<tc:hyperlink url="http://example.invalid/"/>`, media.CapabilityReasonEligible},
		{`<tc:hyperlink url="mailto:info@example.invalid"/>`, media.CapabilityReasonEligible},
		{`<tc:hyperlink url="file:///example.xlsx"/>`, media.CapabilityReasonOfficeExternalReference},
		{`<tc:hyperlink url="\\example.invalid\share\book.xlsx"/>`, media.CapabilityReasonOfficeExternalReference},
		{`<tc:hyperlink url="custom:open"/>`, media.CapabilityReasonOfficeExternalReference},
		{`<tc:hyperlink url="javascript:alert(1)"/>`, media.CapabilityReasonOfficeExternalReference},
		{`<tc:hyperlink url="https://user-a@example.invalid/"/>`, media.CapabilityReasonOfficeExternalReference},
		{`<tc:hyperlink url="https://example.invalid/" src="https://example.invalid/image.png"/>`, media.CapabilityReasonExternalReference},
		{`<tc:hyperlink tc:url="https://example.invalid/"/>`, media.CapabilityReasonExternalReference},
		{`<tc:other url="https://example.invalid/"/>`, media.CapabilityReasonExternalReference},
		{`<tc:hyperlink xml:base="https://example.invalid/" url="https://example.invalid/link"/>`, media.CapabilityReasonExternalReference},
		{`<hyperlink xmlns="urn:example" url="https://example.invalid/"/>`, media.CapabilityReasonExternalReference},
	} {
		data := zipBytes(t, validXLSXEntries(zipEntry{"xl/threadedComments/threadedComment1.xml",
			`<ThreadedComments xmlns="http://schemas.microsoft.com/office/spreadsheetml/2018/threadedcomments" xmlns:tc="` + ns + `">
				<threadedComment ref="A1"><text>Link</text><extLst><ext xmlns="` + sheetNS + `" uri="urn:example"><tc:checksum>0</tc:checksum>` +
				tc.link + `</ext></extLst></threadedComment></ThreadedComments>`}))
		policy := inspectionPolicy(data, "book.xlsx", sheetMIME)
		record := mustInspect(t, bytes.NewReader(data), policy)
		assert.Equal(t, tc.want, record.Reason, tc.link)
		switch tc.want {
		case media.CapabilityReasonOfficeExternalReference:
			policy.AllowOfficeExternalReferences = true
			approved := mustInspect(t, bytes.NewReader(data), policy)
			assert.True(t, approved.Eligible, "%s: %s", tc.link, approved.Reason)
		case media.CapabilityReasonExternalReference:
			policy.AllowOfficeExternalReferences = true
			stillRefused := mustInspect(t, bytes.NewReader(data), policy)
			assert.Equal(t, media.CapabilityReasonExternalReference, stillRefused.Reason, tc.link)
		default:
		}
	}
}

func TestInspectExcelHyperlinkAndLimits(t *testing.T) {
	t.Parallel()
	const mime = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	entries := validXLSXEntries(
		zipEntry{"xl/worksheets/_rels/sheet1.xml.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" TargetMode="External" Type="http://purl.oclc.org/ooxml/officeDocument/relationships/hyperlink" Target="https://example.invalid/"/></Relationships>`},
		zipEntry{"xl/worksheets/sheet1.xml", `<worksheet xmlns="http://purl.oclc.org/ooxml/spreadsheetml/main" xmlns:r="http://purl.oclc.org/ooxml/officeDocument/relationships"><c/><c/><hyperlinks><hyperlink ref="A1" display="https://example.invalid/" r:id="rId1"/></hyperlinks></worksheet>`},
		zipEntry{"xl/styles.xml", `<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><numFmt numFmtId="164" formatCode="\$#,##0_);\(\$#,##0\)"/></styleSheet>`},
		zipEntry{"xl/charts/chart1.xml", `<c:chartSpace xmlns:c="http://schemas.openxmlformats.org/drawingml/2006/chart"><c:numFmt formatCode="\$#,##0_);\(\$#,##0\)"/></c:chartSpace>`},
	)
	entries[1].body = `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><ac:absPath xmlns:ac="http://schemas.microsoft.com/office/spreadsheetml/2010/11/ac" url="C:\Budgets\"/></workbook>`
	data := zipBytes(t, entries)
	policy := inspectionPolicy(data, "table.xlsx", mime)
	require.True(t, mustInspect(t, bytes.NewReader(data), policy).Eligible)
	entries[2].body = strings.Replace(entries[2].body, "/hyperlink", "/image", 1)
	data = zipBytes(t, entries)
	policy = inspectionPolicy(data, "table.xlsx", mime)
	policy.MaxCells = 1
	policy.AllowOfficeExternalReferences = true
	require.Equal(t, media.CapabilityReasonSemanticUnits, mustInspect(t, bytes.NewReader(data), policy).Reason)
	data = zipBytes(t, append(entries, zipEntry{"xl/other.xml", `<img src="https://example.invalid/"/>`}))
	policy = inspectionPolicy(data, "table.xlsx", mime)
	policy.AllowOfficeExternalReferences = true
	require.Equal(t, media.CapabilityReasonExternalReference, mustInspect(t, bytes.NewReader(data), policy).Reason)
}

const (
	sheetMIME = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	wordMIME  = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	sheetNS   = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
)

func sheetPartEntries(ns, root, body string, types ...string) []zipEntry {
	entries := validXLSXEntries(zipEntry{"xl/data.xml", `<` + root + ` xmlns="` + ns + `">` + body + `</` + root + `>`})
	for _, typ := range types {
		override := `<Override PartName="/xl/data.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.` + typ + `+xml"/>`
		entries[0].body = strings.Replace(entries[0].body, "</Types>", override+"</Types>", 1)
	}
	return entries
}

func wordPartEntries(part zipEntry) []zipEntry {
	return []zipEntry{
		{"[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/word/document.xml" ContentType="` + wordMIME + `.main+xml"/></Types>`},
		{"word/document.xml", `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"/>`},
		{part.name, `<root xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:xs="http://www.w3.org/2001/XMLSchema" xmlns:ma="http://schemas.microsoft.com/office/2006/metadata/properties/metaAttributes">` + part.body + `</root>`},
	}
}

func TestInspectOfficeAddressText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ ns, typ, body string }{
		{sheetNS, "pivotCacheDefinition", `<s v="https://example.invalid/"/>`},
		{sheetNS, "pivotCacheRecords", `<s v="https://example.invalid/"/>`},
		{sheetNS, "pivotTable", `<dataField name="https://example.invalid/"/>`},
		{sheetNS, "worksheet", `<dataValidation prompt="https://example.invalid/"/>`},
		{"http://purl.oclc.org/ooxml/spreadsheetml/main", "worksheet", `<dataValidation prompt="https://example.invalid/"/>`},
		{sheetNS, "worksheet", `<dataValidation xmlns="http://schemas.microsoft.com/office/spreadsheetml/2009/9/main" prompt="https://example.invalid/"/>`},
	} {
		root := tc.typ
		if root == "pivotTable" {
			root = "pivotTableDefinition"
		}
		data := zipBytes(t, sheetPartEntries(tc.ns, root, tc.body, tc.typ))
		record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "book.xlsx", sheetMIME))
		require.True(t, record.Eligible, "%s %s %s: %s", tc.ns, tc.typ, tc.body, record.Reason)
	}
	for _, part := range []zipEntry{
		{"word/header1.xml", `<w:alias w:val="https://example.invalid/"/>`},
		{"word/settings.xml", `<sl:schema xmlns:sl="http://schemas.openxmlformats.org/schemaLibrary/2006/main" sl:uri="https://example.invalid/schema"/>`},
		{"word/settings.xml", `<w16:ext xmlns:w16="http://schemas.microsoft.com/office/word/2018/wordml" w16:uri="https://example.invalid/extension"/>`},
		{"customXml/item1.xml", `<xs:element ma:description="https://example.invalid/"/>`},
		{"customXml/item1.xml", `<xs:element default="https://example.invalid/"/>`},
	} {
		data := zipBytes(t, wordPartEntries(part))
		record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "report.docx", wordMIME))
		require.True(t, record.Eligible, "%s: %s", part.body, record.Reason)
	}

	entries := sheetPartEntries(sheetNS, "table", `<tableColumns><tableColumn name="https://example.invalid/"/></tableColumns>`, "table")
	entries[0].body = strings.Replace(entries[0].body, "</Types>", `
		<Override PartName="/xl/slicerCaches/slicerCache1.xml" ContentType="application/vnd.ms-excel.slicerCache+xml"/>
		<Override PartName="/xl/slicers/slicer1.xml" ContentType="application/vnd.ms-excel.slicer+xml"/>
		<Override PartName="/xl/drawings/drawing1.xml" ContentType="application/vnd.openxmlformats-officedocument.drawing+xml"/>
	</Types>`, 1)
	data := zipBytes(t, append(entries,
		zipEntry{"xl/slicerCaches/slicerCache1.xml", `<slicerCacheDefinition xmlns="http://schemas.microsoft.com/office/spreadsheetml/2009/9/main" sourceName="https://example.invalid/"/>`},
		zipEntry{"xl/slicers/slicer1.xml", `<slicers xmlns="http://schemas.microsoft.com/office/spreadsheetml/2009/9/main"><slicer caption="https://example.invalid/" name="https://example.invalid/"/></slicers>`},
		zipEntry{"xl/drawings/drawing1.xml", `<wsDr xmlns="http://schemas.openxmlformats.org/drawingml/2006/spreadsheetDrawing">
			<twoCellAnchor><graphicFrame><nvGraphicFramePr><cNvPr id="1" name="https://example.invalid/"/></nvGraphicFramePr>
			<a:graphic xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><a:graphicData uri="http://schemas.microsoft.com/office/drawing/2010/slicer">
			<slicer xmlns="http://schemas.microsoft.com/office/drawing/2010/slicer" name="https://example.invalid/"/>
			</a:graphicData></a:graphic></graphicFrame></twoCellAnchor></wsDr>`},
	))
	record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "book.xlsx", sheetMIME))
	require.True(t, record.Eligible, record.Reason)
}

func TestInspectExcelExtensionIdentifiers(t *testing.T) {
	t.Parallel()
	for _, ns := range []string{sheetNS, "http://purl.oclc.org/ooxml/spreadsheetml/main"} {
		entries := validXLSXEntries(
			zipEntry{"xl/xmlMaps.xml", `<MapInfo xmlns="` + ns + `" SelectionNamespaces="xmlns:e='https://example.invalid/schema'">
				<Schema ID="1" Namespace="https://example.invalid/schema"/></MapInfo>`},
			zipEntry{"xl/charts/chart1.xml", `<chartSpace xmlns="http://schemas.openxmlformats.org/drawingml/2006/chart">
				<extLst><ext uri="https://example.invalid/chart"/></extLst></chartSpace>`},
			zipEntry{"xl/charts/chartEx1.xml", `<chartSpace xmlns="http://schemas.microsoft.com/office/drawing/2014/chartex">
				<extLst><ext uri="https://example.invalid/chart"/></extLst></chartSpace>`},
		)
		entries[1].body = `<workbook xmlns="` + ns + `">
			<smartTagTypes><smartTagType name="Tag" namespaceUri="https://example.invalid/tag"/></smartTagTypes>
			<extLst><ext uri="https://example.invalid/workbook"/></extLst>
		</workbook>`
		data := zipBytes(t, entries)
		record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "book.xlsx", sheetMIME))
		require.True(t, record.Eligible, "%s: %s", ns, record.Reason)
	}
}

func TestInspectOfficeOutsideLoads(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		root, body string
		types      []string
	}{
		{"worksheet", `<oleObject link="https://example.invalid/"/>`, []string{"worksheet"}},
		{"worksheet", `<extLst><ext uri="https://example.invalid/id" src="https://example.invalid/image.png"/></extLst>`, []string{"worksheet"}},
		{"workbook", `<smartTagType namespaceUri="https://example.invalid/tag" url="https://example.invalid/"/>`, []string{"sheet.main"}},
		{"MapInfo", `<Schema ID="1" Namespace="https://example.invalid/schema" SchemaRef="https://example.invalid/schema.xsd"/>`, []string{"xmlMaps"}},
		{"connections", `<connection sourceFile="https://example.invalid/book.xlsx"/>`, []string{"connections"}},
		{"connections", `<connection><webPr url="https://example.invalid/"/></connection>`, []string{"connections"}},
		{"worksheet", `<img xmlns="urn:example" src="https://example.invalid/"/>`, []string{"worksheet"}},
		{"table", `<webPr url="https://example.invalid/"/>`, []string{"table", "connections"}},
		{"connections", `<connection refreshOnLoad="1"><webPr url="https://example.invalid/"/></connection>`, []string{"worksheet"}},
		{"pivotCacheRecords", `<s v="https://example.invalid/"/>`, nil},
	} {
		data := zipBytes(t, sheetPartEntries(sheetNS, tc.root, tc.body, tc.types...))
		policy := inspectionPolicy(data, "book.xlsx", sheetMIME)
		policy.AllowOfficeExternalReferences = true
		require.Equal(t, media.CapabilityReasonExternalReference, mustInspect(t, bytes.NewReader(data), policy).Reason, "%v %s", tc.types, tc.body)
	}
	for _, part := range []zipEntry{
		{"word/header1.xml", `<w:fldSimple w:instr='INCLUDEPICTURE "https://example.invalid/image.png"'/>`},
		{"word/header1.xml", `<w:objectLink w:fieldCodes="https://example.invalid/"/>`},
		{"word/settings.xml", `<w:connectString w:val="https://example.invalid/"/>`},
		{"word/settings.xml", `<w:query w:val="https://example.invalid/"/>`},
		{"word/settings.xml", `<w:udl w:val="https://example.invalid/"/>`},
		{"word/settings.xml", `<w:smartTagType w:url="https://example.invalid/"/>`},
		{"word/settings.xml", `<sl:schema xmlns:sl="http://purl.oclc.org/ooxml/schemaLibrary/main" sl:schemaLocation="https://example.invalid/schema"/>`},
		{"word/settings.xml", `<w:ext uri="https://example.invalid/"/>`},
		{"word/settings.xml", `<w16:ext xmlns:w16="http://schemas.microsoft.com/office/word/2018/wordml" uri="https://example.invalid/"/>`},
		{"word/header1.xml", `<wp:docPr xmlns:wp="http://schemas.openxmlformats.org/drawingml/2006/wordprocessingDrawing" w:name="https://example.invalid/"/>`},
		{"word/header1.xml", `<v:imagedata xmlns:v="urn:schemas-microsoft-com:vml" src="https://example.invalid/"/>`},
		{"customXml/item1.xml", `<xi:include xmlns:xi="http://www.w3.org/2001/XInclude" href="https://example.invalid/"/>`},
		{"customXml/item1.xml", `<xs:redefine schemaLocation="https://example.invalid/fields.xsd"/>`},
	} {
		data := zipBytes(t, wordPartEntries(part))
		policy := inspectionPolicy(data, "report.docx", wordMIME)
		policy.AllowOfficeExternalReferences = true
		require.Equal(t, media.CapabilityReasonExternalReference, mustInspect(t, bytes.NewReader(data), policy).Reason, part.body)
	}
}

func TestInspectWordDrawingMetadata(t *testing.T) {
	t.Parallel()
	const mime = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	for _, tc := range []struct {
		name, drawing string
	}{
		{"extension", `<a:ext xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" uri="http://schemas.microsoft.com/office/drawing/2008/diagram"/>`},
		{"diagram version", `<dsp:dataModelExt xmlns:dsp="http://schemas.microsoft.com/office/drawing/2008/diagram" minVer="http://schemas.openxmlformats.org/drawingml/2006/diagram"/>`},
		{"diagram layout", `<dgm:layoutDef xmlns:dgm="http://schemas.openxmlformats.org/drawingml/2006/diagram" minVer="http://schemas.openxmlformats.org/drawingml/2006/diagram"/>`},
		{"description", `<wp:docPr xmlns:wp="http://schemas.openxmlformats.org/drawingml/2006/wordprocessingDrawing" descr="Chart from https://example.invalid/"/>`},
		{"title", `<pic:cNvPr xmlns:pic="http://schemas.openxmlformats.org/drawingml/2006/picture" title="https://example.invalid/"/>`},
		{"drawing name", `<wp:docPr xmlns:wp="http://schemas.openxmlformats.org/drawingml/2006/wordprocessingDrawing" name="https://example.invalid/"/>`},
		{"strict drawing name", `<wp:docPr xmlns:wp="http://purl.oclc.org/ooxml/drawingml/wordprocessingDrawing" name="C:\Images\chart.png"/>`},
		{"picture name", `<pic:cNvPr xmlns:pic="http://schemas.openxmlformats.org/drawingml/2006/picture" name="https://example.invalid/"/>`},
		{"shape name", `<wps:cNvPr xmlns:wps="http://schemas.microsoft.com/office/word/2010/wordprocessingShape" name="https://example.invalid/"/>`},
		{"chart shape name", `<cdr:cNvPr xmlns:cdr="http://purl.oclc.org/ooxml/drawingml/chartDrawing" name="https://example.invalid/"/>`},
		{"drawing properties", `<a:cNvPr xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" name="https://example.invalid/"/>`},
		{"Office extension", `<ext xmlns="http://schemas.microsoft.com/office/2019/extlst" uri="https://example.invalid/extension"/>`},
		{"model extension", `<ext xmlns="http://schemas.microsoft.com/office/drawing/2017/model3d" uri="https://example.invalid/extension"/>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := zipBytes(t, []zipEntry{
				{"[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/word/document.xml" ContentType="` + mime + `.main+xml"/></Types>`},
				{"word/document.xml", `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:drawing>` + tc.drawing + `</w:drawing></w:r></w:p></w:body></w:document>`},
			})
			record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "report.docx", mime))
			require.True(t, record.Eligible, record.Reason)
		})
	}
}

func TestInspectWordHyperlinkAndLimits(t *testing.T) {
	t.Parallel()
	const mime = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	entries := []zipEntry{
		{"[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/word/document.xml" ContentType="` + mime + `.main+xml"/></Types>`},
		{"word/_rels/document.xml.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="r1" TargetMode="External" Type="http://purl.oclc.org/ooxml/officeDocument/relationships/hyperlink" Target="https://example.invalid/"/></Relationships>`},
		{"word/document.xml", `<w:document xmlns:w="http://purl.oclc.org/ooxml/wordprocessingml/main" xmlns:r="http://purl.oclc.org/ooxml/officeDocument/relationships"><w:body><w:p><w:hyperlink r:id="r1" w:tooltip="https://example.invalid/"><w:r><w:t>Café</w:t></w:r></w:hyperlink></w:p></w:body></w:document>`},
		{"word/settings.xml", `<w:compatSetting xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" w:uri="http://schemas.microsoft.com/office/word"/>`},
		{"customXml/itemProps1.xml", `<ds:schemaRef xmlns:ds="http://schemas.openxmlformats.org/officeDocument/2006/customXml" ds:uri="https://example.invalid/schema"/>`},
		{"customXml/item1.xml", `<xs:schema xmlns:xs="http://www.w3.org/2001/XMLSchema" targetNamespace="https://example.invalid/schema"><xs:import namespace="https://example.invalid/fields" schemaLocation="https://example.invalid/fields.xsd"/></xs:schema>`},
	}
	data := zipBytes(t, entries)
	policy := inspectionPolicy(data, "report.docx", mime)
	record := mustInspect(t, bytes.NewReader(data), policy)
	require.True(t, record.Eligible, record.Reason)
	require.EqualValues(t, 4, record.Measurements.Characters)
	require.EqualValues(t, 1, record.Measurements.TextLines)
	t.Run("linked template", func(t *testing.T) {
		settings := zipEntry{"word/settings.xml", `<w:attachedTemplate xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" r:id="r1"/>`}
		rels := zipEntry{"word/_rels/settings.xml.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
			<Relationship Id="r1" TargetMode="External" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/attachedTemplate" Target="https://example.invalid/template.dotx"/>
		</Relationships>`}
		data := zipBytes(t, append(wordPartEntries(settings), rels))
		record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "report.docx", mime))
		require.Equal(t, media.CapabilityReasonOfficeExternalReference, record.Reason)
	})
	for _, part := range []zipEntry{
		{"word/schema.xml", `<xs:import xmlns:xs="http://www.w3.org/2001/XMLSchema" schemaLocation="https://example.invalid/fields.xsd"/>`},
		{"customXml/item2.xml", `<xs:include xmlns:xs="http://www.w3.org/2001/XMLSchema" schemaLocation="https://example.invalid/fields.xsd"/>`},
	} {
		t.Run(part.name, func(t *testing.T) {
			data := zipBytes(t, append(entries, part))
			policy := inspectionPolicy(data, "report.docx", mime)
			require.Equal(t, media.CapabilityReasonExternalReference, mustInspect(t, bytes.NewReader(data), policy).Reason)
		})
	}
	entries[2].body = strings.Replace(entries[2].body, "</w:p>", `<w:other r:link="r1"/></w:p>`, 1)
	data = zipBytes(t, entries)
	policy = inspectionPolicy(data, "report.docx", mime)
	require.Equal(t, media.CapabilityReasonOfficeExternalReference, mustInspect(t, bytes.NewReader(data), policy).Reason)
	policy.AllowOfficeExternalReferences = true
	policy.MaxCharacters = 3
	require.Equal(t, media.CapabilityReasonSemanticUnits, mustInspect(t, bytes.NewReader(data), policy).Reason)
}

func TestInspectWordTextOutsideBody(t *testing.T) {
	t.Parallel()
	const docx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	const odt = "application/vnd.oasis.opendocument.text"
	for _, tc := range []struct {
		filename, mime string
		entries        []zipEntry
	}{
		{"report.docx", docx, []zipEntry{
			{"[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/word/document.xml" ContentType="` + docx + `.main+xml"/><Override PartName="/parts/top.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.header+xml"/></Types>`},
			{"word/_rels/document.xml.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="r1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/header" Target="../parts/top.xml"/></Relationships>`},
			{"word/document.xml", `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><w:body><w:p><w:r><w:t>Body</w:t></w:r></w:p><w:sectPr><w:headerReference w:type="default" r:id="r1"/></w:sectPr></w:body></w:document>`},
			{"parts/top.xml", `<w:hdr xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:p><w:r><w:t>Header</w:t></w:r></w:p></w:hdr>`},
		}},
		{"report.odt", odt, []zipEntry{
			{"mimetype", odt},
			{"META-INF/manifest.xml", `<manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0"/>`},
			{"content.xml", `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"><office:body><office:text><text:p>Body</text:p></office:text></office:body></office:document-content>`},
			{"styles.xml", `<office:document-styles xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:style="urn:oasis:names:tc:opendocument:xmlns:style:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"><office:master-styles><style:master-page style:name="Default"><style:footer><text:p>Page<text:s text:c="2"/></text:p></style:footer></style:master-page></office:master-styles></office:document-styles>`},
		}},
	} {
		t.Run(tc.filename, func(t *testing.T) {
			data := zipBytes(t, tc.entries)
			policy := inspectionPolicy(data, tc.filename, tc.mime)
			policy.MaxCharacters = 10
			record := mustInspect(t, bytes.NewReader(data), policy)
			require.True(t, record.Eligible, record.Reason)
			require.EqualValues(t, 10, record.Measurements.Characters)
			require.EqualValues(t, 2, record.Measurements.TextLines)
			policy.MaxCharacters--
			require.Equal(t, media.CapabilityReasonSemanticUnits, mustInspect(t, bytes.NewReader(data), policy).Reason)
		})
	}
}

func TestInspectOpenDocumentPresentation(t *testing.T) {
	t.Parallel()
	const mime = "application/vnd.oasis.opendocument.presentation"
	const slide = `<d:page><d:frame><d:text-box/></d:frame></d:page>`
	for _, tc := range []struct {
		name, body string
		reason     media.CapabilityReason
	}{
		{"two slides", `<office:presentation>` + slide + `<d:page><d:page-thumbnail/></d:page></office:presentation>`, media.CapabilityReasonEligible},
		{"over limit", `<office:presentation>` + strings.Repeat(slide, 3) + `</office:presentation>`, media.CapabilityReasonSemanticUnits},
		{"wrong body", `<office:text>` + slide + `</office:text>`, media.CapabilityReasonMalformed},
		{"wrong namespace", `<office:presentation><page/></office:presentation>`, media.CapabilityReasonMalformed},
		{"missing slides", `<office:presentation/>`, media.CapabilityReasonMalformed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := zipBytes(t, []zipEntry{
				{"mimetype", mime},
				{"META-INF/manifest.xml", `<manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0"/>`},
				{"content.xml", `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:d="urn:oasis:names:tc:opendocument:xmlns:drawing:1.0"><office:body>` + tc.body + `</office:body></office:document-content>`},
			})
			policy := inspectionPolicy(data, "deck.odp", mime)
			policy.MaxSlides = 2
			policy.AllowOfficeExternalReferences = true
			record := mustInspect(t, bytes.NewReader(data), policy)
			require.Equal(t, tc.reason, record.Reason)
			if record.Eligible {
				require.Equal(t, "odp", record.Format)
				require.Equal(t, "presentation", record.MediaFamily)
				require.EqualValues(t, 2, record.Measurements.Slides)
			}
		})
	}
}

func TestInspectLinkedSheet(t *testing.T) {
	t.Parallel()
	const sheet = `<table:table table:name="'file:///rates.ods'#Sheet1"><table:table-source xlink:href="../rates.ods"/><table:table-row><table:table-cell/></table:table-row></table:table>`
	const cell = `<table:table table:name="Costs"><table:table-row><table:table-cell table:formula="of:=['file:///rates.ods'#$Sheet1.A1]"/></table:table-row></table:table>`
	const expression = `<table:named-expressions><table:named-expression table:name="rate" table:base-cell-address="$Budget.$A$1" table:expression="[&apos;file:///rates.ods&apos;#$Sheet1.A1]*2"/></table:named-expressions>`
	for _, tc := range []struct {
		name, source string
		reason       media.CapabilityReason
	}{
		{"linked sheet", sheet, media.CapabilityReasonOfficeExternalReference},
		{"cell formula", cell, media.CapabilityReasonOfficeExternalReference},
		{"literal", strings.Replace(cell, "['file:///rates.ods'#$Sheet1.A1]", "&quot;Ticket '#5&quot;", 1), media.CapabilityReasonEligible},
		{"named literal", strings.Replace(expression, "[&apos;file:///rates.ods&apos;#$Sheet1.A1]*2", "&quot;Ticket &quot;&quot;'#5&quot;&quot;&quot;", 1), media.CapabilityReasonEligible},
		{"quoted sheet", strings.Replace(cell, "['file:///rates.ods'#$Sheet1.A1]", "['Sales''#5'.A1]", 1), media.CapabilityReasonEligible},
		{"quoted workbook", strings.Replace(cell, "file:///rates.ods", "rates&quot;Q1.ods", 1), media.CapabilityReasonOfficeExternalReference},
		{"named expression", expression, media.CapabilityReasonOfficeExternalReference},
		{"prefixed named expression", strings.Replace(expression, `table:expression="`, `table:expression="of:=`, 1), media.CapabilityReasonOfficeExternalReference},
		{"cached named expression", sheet + expression, media.CapabilityReasonOfficeExternalReference},
		{"local expression", strings.Replace(expression, "[&apos;file:///rates.ods&apos;#$Sheet1.A1]", "[.B1]", 1), media.CapabilityReasonEligible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, policy := linkedSheetFixture(t, tc.source)
			require.Equal(t, tc.reason, mustInspect(t, bytes.NewReader(data), policy).Reason)
			policy.AllowOfficeExternalReferences = true
			require.True(t, mustInspect(t, bytes.NewReader(data), policy).Eligible)
		})
	}
}

func linkedSheetFixture(t *testing.T, source string) ([]byte, media.InspectionPolicy) {
	t.Helper()
	const mime = "application/vnd.oasis.opendocument.spreadsheet"
	data := zipBytes(t, []zipEntry{
		{"mimetype", mime},
		{"META-INF/manifest.xml", `<manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0"/>`},
		{"content.xml", `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0" xmlns:xlink="http://www.w3.org/1999/xlink"><office:body><office:spreadsheet><table:table table:name="Budget"><table:table-row><table:table-cell table:formula="of:=rate"/></table:table-row></table:table>` + source + `</office:spreadsheet></office:body></office:document-content>`},
	})
	return data, inspectionPolicy(data, "budget.ods", mime)
}

func TestInspectOpenDocumentTemplates(t *testing.T) {
	t.Parallel()
	const mime = "application/vnd.oasis.opendocument.text"
	for target, reason := range map[string]media.CapabilityReason{
		"../letter.ott":                                  media.CapabilityReasonEligible,
		"https://example.invalid/letter.ott":             media.CapabilityReasonOfficeExternalReference,
		`\\server\templates\letter.ott`:                  media.CapabilityReasonEligible,
		"file:////server/templates/letter.ott":           media.CapabilityReasonEligible,
		"file://server/templates/letter.ott":             media.CapabilityReasonOfficeExternalReference,
		"smb://server/templates/letter.ott":              media.CapabilityReasonOfficeExternalReference,
		"bad%path":                                       media.CapabilityReasonOfficeExternalReference,
		"file:///templates/letter.ott":                   media.CapabilityReasonEligible,
		"http:example.invalid/letter.ott":                media.CapabilityReasonOfficeExternalReference,
		"http://example.invalid/%zz/letter.ott":          media.CapabilityReasonOfficeExternalReference,
		"http://example.invalid/let&#9;ter.ott":          media.CapabilityReasonOfficeExternalReference,
		"vnd.sun.star.webdav:example.invalid/letter.ott": media.CapabilityReasonOfficeExternalReference,
	} {
		t.Run(target, func(t *testing.T) {
			data := zipBytes(t, []zipEntry{
				{"mimetype", mime},
				{"META-INF/manifest.xml", `<manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0"/>`},
				{"content.xml", `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"><office:body><office:text/></office:body></office:document-content>`},
				{"meta.xml", `<meta:template xmlns:meta="urn:oasis:names:tc:opendocument:xmlns:meta:1.0" xmlns:xlink="http://www.w3.org/1999/xlink" xlink:href="` + target + `" xlink:actuate="onRequest"/>`},
			})
			policy := inspectionPolicy(data, "report.odt", mime)
			require.Equal(t, reason, mustInspect(t, bytes.NewReader(data), policy).Reason)
		})
	}
}

func TestInspectOpenDocumentLinks(t *testing.T) {
	t.Parallel()
	const mime = "application/vnd.oasis.opendocument.text"
	for _, tc := range []struct {
		name, body string
		reason     media.CapabilityReason
	}{
		{"web", `<text:a xlink:href="https://example.invalid/">Link</text:a>`, media.CapabilityReasonEligible},
		{"shape", `<draw:a xlink:href="mailto:test@example.invalid" xlink:actuate="onRequest"/>`, media.CapabilityReasonEligible},
		{"embedded", `<draw:image xlink:href="Pictures/local.png"/>`, media.CapabilityReasonEligible},
		{"embedded with base", `<draw:image xlink:href="local.png" xml:base="Pictures/"/>`, media.CapabilityReasonEligible},
		{"inherited base", `<draw:frame xml:base="Pictures/"><draw:image xlink:href="local.png"/></draw:frame>`, media.CapabilityReasonEligible},
		{"missing under base", `<draw:image xml:base="Other/" xlink:href="Pictures/local.png"/>`, media.CapabilityReasonOfficeExternalReference},
		{"escaping base", `<draw:image xml:base="../" xlink:href="Pictures/local.png"/>`, media.CapabilityReasonExternalReference},
		{"linked section", `<text:section-source xlink:href="../chapter.odt"/>`, media.CapabilityReasonOfficeExternalReference},
		{"linked", `<draw:image xlink:href="logo.png"/>`, media.CapabilityReasonOfficeExternalReference},
		{"file", `<text:a xlink:href="file:///example.odt"/>`, media.CapabilityReasonOfficeExternalReference},
		{"automatic", `<text:a xlink:href="https://example.invalid" xlink:actuate="onLoad"/>`, media.CapabilityReasonOfficeExternalReference},
		{"base", `<text:a xml:base="https://example.invalid/" xlink:href="file:///example.odt"/>`, media.CapabilityReasonExternalReference},
		{"other markup", `<other xlink:href="https://example.invalid/"/>`, media.CapabilityReasonExternalReference},
		{"repeated spaces", `<text:s text:c="500"/><draw:image xlink:href="logo.png"/>`, media.CapabilityReasonSemanticUnits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := zipBytes(t, []zipEntry{
				{"mimetype", mime},
				{"META-INF/manifest.xml", `<manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0"/>`},
				{"content.xml", `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0" xmlns:draw="urn:oasis:names:tc:opendocument:xmlns:drawing:1.0" xmlns:xlink="http://www.w3.org/1999/xlink"><office:body><office:text><text:p>` + tc.body + `</text:p></office:text></office:body></office:document-content>`},
				{"Pictures/local.png", "synthetic image"},
			})
			policy := inspectionPolicy(data, "report.odt", mime)
			policy.MaxCharacters = 100
			require.Equal(t, tc.reason, mustInspect(t, bytes.NewReader(data), policy).Reason)
			policy.AllowOfficeExternalReferences = true
			want := tc.reason
			if want == media.CapabilityReasonOfficeExternalReference {
				want = media.CapabilityReasonEligible
			}
			require.Equal(t, want, mustInspect(t, bytes.NewReader(data), policy).Reason)
		})
	}
}

func TestInspectRejectsEncryptedZIPEntry(t *testing.T) {
	t.Parallel()
	data := zipBytes(t, validPPTXEntries(zipEntry{name: "slides/one.xml", body: "safe"}))
	// Both the local and central directory general-purpose flags carry bit 0.
	data[6] |= 1
	central := bytes.Index(data, []byte("PK\x01\x02"))
	require.NotEqual(t, -1, central)
	data[central+8] |= 1

	record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "deck.pptx", "application/vnd.openxmlformats-officedocument.presentationml.presentation"))
	assert.False(t, record.Eligible)
	assert.Equal(t, media.CapabilityReasonEncryptedContainer, record.Reason)
}

func TestInspectRejectsMalformedAndExternallyReferentialContainerXML(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		body   string
		reason media.CapabilityReason
	}{
		{name: "malformed XML", body: `<worksheet><c></worksheet>`, reason: media.CapabilityReasonMalformed},
		{name: "multiple roots", body: `<worksheet/><worksheet/>`, reason: media.CapabilityReasonMalformed},
		{name: "external DTD", body: `<!DOCTYPE worksheet SYSTEM "https://example.invalid/sheet.dtd"><worksheet/>`, reason: media.CapabilityReasonExternalReference},
		{name: "public DTD", body: `<!DOCTYPE worksheet PUBLIC "-//EXAMPLE//DTD Sheet//EN" "sheet.dtd"><worksheet/>`, reason: media.CapabilityReasonExternalReference},
		{name: "foreign number format", body: `<worksheet xmlns:x="urn:example"><x:numFmt formatCode="https://example.invalid/format"/></worksheet>`, reason: media.CapabilityReasonExternalReference},
		{name: "no-namespace schema", body: `<worksheet xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:noNamespaceSchemaLocation="https://example.invalid/sheet.xsd"/>`, reason: media.CapabilityReasonExternalReference},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			data := zipBytes(t, validXLSXEntries(zipEntry{name: "xl/worksheets/sheet1.xml", body: tt.body}))
			record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "book.xlsx",
				"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"))
			assert.False(t, record.Eligible)
			assert.Equal(t, tt.reason, record.Reason)
		})
	}
}

func TestInspectRejectsExternalReferenceInEPUBContent(t *testing.T) {
	t.Parallel()
	content := []string{
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="https://example.invalid/tracker.png"/></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml" xml:base="https://example.invalid/"><body><img src="tracker.png"/></body></html>`,
		`<?xml-stylesheet href="https://example.invalid/book.css"?><html xmlns="http://www.w3.org/1999/xhtml"/>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img srcset="cover.png 1x, https://example.invalid/cover.png 2x"/></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><body style="background: url(https://example.invalid/paper.png)"/></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><head><style>@import url("https://example.invalid/book.css");</style></head><body/></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><head><style>body { background: url(https://example.invalid/paper.png) }</style></head><body/></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><video poster="https://example.invalid/poster.png"/></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><object data="https://example.invalid/embed.bin"/></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><embed src="https://example.invalid/embed.bin"/></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><div background="https://example.invalid/paper.png"/></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml" xmlns:xlink="http://www.w3.org/1999/xlink"><body><svg xmlns="http://www.w3.org/2000/svg"><use xlink:href="https://example.invalid/icons.svg#a"/></svg></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="file:///etc/passwd"/></body></html>`,
		// Hostless scheme forms still reach the network.
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="http:169.254.169.254/latest/meta-data"/></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="https:/tracker.example"/></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="http:/\\169.254.169.254\latest"/></body></html>`,
		// UNC is the Windows spelling of a protocol-relative reference.
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="\\169.254.169.254\latest\meta-data"/></body></html>`,
		// A drive letter parses as a one-letter scheme, which no allowlist holds.
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="C:\secret.txt"/></body></html>`,
		// A backslash-rooted path is the third spelling of the same idea.
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="\Users\victim\secret.txt"/></body></html>`,
		// Alt text is exempt, but a MathML image reference is a real locator.
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><math xmlns="http://www.w3.org/1998/Math/MathML" altimg="https://example.invalid/f.png"><mi>x</mi></math></body></html>`,
		// A consumer decodes before resolving, so each spelling also encodes.
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="C%3A%5Csecret.txt"/></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="%5CUsers%5Cvictim%5Csecret.txt"/></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="%2f%2fhost%2fpath"/></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="\Users/victim/secret.txt"/></body></html>`,
		// A separator-normalizing consumer reads "/\host" as "//host", so both
		// mirrored spellings name a host. Only "\/" used to be caught.
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="/\host\share\x"/></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="%2f%5chost%5cshare"/></body></html>`,
		// A base is a locator too, and is classified by the same rule.
		`<html xmlns="http://www.w3.org/1999/xhtml" xml:base="C:/secret/"><body><img src="cover.png"/></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml" xml:base="C:\secret\"><body><img src="cover.png"/></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml" xml:base="\\host\share\"><body><img src="cover.png"/></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="C:/secret.txt"/></body></html>`,
		`<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="d:/secret.txt"/></body></html>`,
	}
	for _, chapter := range content {
		data := zipBytes(t, validEPUBEntries(
			zipEntry{name: "OPS/content.opf", body: `<package><manifest><item id="chapter" href="chapter.xhtml"/></manifest><spine><itemref idref="chapter"/></spine></package>`},
			zipEntry{name: "OPS/chapter.xhtml", body: chapter},
		))
		record := mustInspect(t, bytes.NewReader(data),
			inspectionPolicy(data, "book.epub", "application/epub+zip"))
		assert.False(t, record.Eligible)
		assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
	}
}

// Every resource a package names lives inside the container, so a reference
// that climbs past the root names a file on the host. How far is far enough
// depends on where the entry sits, so the rule counts depth rather than
// matching "..": the same value escapes from one entry and not from another.
func TestInspectRejectsArchiveEscapingReference(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, entry, reference string
		eligible               bool
	}{
		{name: "escapes from chapter", entry: "OPS/text/chapter.xhtml",
			reference: "../../../../etc/passwd"},
		{name: "escapes with backslashes", entry: "OPS/text/chapter.xhtml",
			reference: `..\..\..\..\etc\passwd`},
		// A consumer decodes the reference before resolving it.
		{name: "escapes percent-encoded", entry: "OPS/text/chapter.xhtml",
			reference: "%2e%2e/%2e%2e/%2e%2e/%2e%2e/etc/passwd"},
		{name: "escapes with encoded separators", entry: "OPS/text/chapter.xhtml",
			reference: "..%2f..%2f..%2f..%2fetc/passwd"},
		// A consumer discards a tab or newline anywhere in a reference, and
		// spaces at either end, before it resolves the rest.
		{name: "escapes across a tab", entry: "OPS/text/chapter.xhtml",
			reference: "..\t/../../../etc/passwd"},
		{name: "escapes across a newline", entry: "OPS/text/chapter.xhtml",
			reference: "../\n../../../etc/passwd"},
		// A stray percent is not an escape sequence and must not be read as one.
		{name: "unencodable text value", entry: "OPS/text/chapter.xhtml",
			reference: "100% cover", eligible: true},
		{name: "escapes from a shallower entry", entry: "OPS/chapter.xhtml",
			reference: "../../outside"},
		{name: "stays inside from a deeper entry", entry: "OPS/text/chapter.xhtml",
			reference: "../../outside", eligible: true},
		{name: "ordinary sibling reference", entry: "OPS/text/chapter.xhtml",
			reference: "../Images/cover.png", eligible: true},
		{name: "plain text attribute value", entry: "OPS/text/chapter.xhtml",
			reference: "Cover Image", eligible: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			href := strings.TrimPrefix(tt.entry, "OPS/")
			data := zipBytes(t, validEPUBEntries(
				zipEntry{name: "OPS/content.opf", body: `<package><manifest><item id="c" href="` + href +
					`"/></manifest><spine><itemref idref="c"/></spine></package>`},
				zipEntry{name: tt.entry, body: `<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="` +
					tt.reference + `"/></body></html>`},
				zipEntry{name: "OPS/Images/cover.png", body: "png"},
			))
			record := mustInspect(t, bytes.NewReader(data),
				inspectionPolicy(data, "book.epub", "application/epub+zip"))
			assert.Equal(t, tt.eligible, record.Eligible, record.Reason)
			if !tt.eligible {
				assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
			}
		})
	}

	// A base moves where later references resolve from, so containment follows
	// it. Measuring against the entry's own directory let a base spend the
	// distance and a reference cross the root after it.
	bases := []struct {
		name, base, reference string
		eligible              bool
	}{
		{name: "base spends the distance", base: "../", reference: "../../outside"},
		{name: "base spends more", base: "../../", reference: "../outside"},
		{name: "base stays inside", base: "../", reference: "../outside", eligible: true},
		// A base names a document, so only a trailing slash descends a level.
		{name: "file-like base does not descend", base: "a", reference: "../../../outside"},
		{name: "file-like base keeps its depth", base: "a", reference: "../outside", eligible: true},
		{name: "nested file-like base", base: "assets/base.xhtml", reference: "../../../../outside"},
		{name: "nested file-like base stays inside", base: "assets/base.xhtml",
			reference: "../../outside", eligible: true},
		{name: "parent file-like base", base: "../foo", reference: "../../outside"},
		// Descending by a base means more distance is needed to leave.
		{name: "base descends and stays inside", base: "images/",
			reference: "../../../outside", eligible: true},
		{name: "base descends and still leaves", base: "images/",
			reference: "../../../../outside"},
		// A consumer decodes the base too, so an encoded base moves the origin.
		{name: "encoded base spends the distance", base: "%2e%2e/",
			reference: "../../outside"},
		{name: "encoded base spends more", base: "%2e%2e/%2e%2e/",
			reference: "../outside"},
		{name: "encoded base stays inside", base: "%2e%2e/",
			reference: "../outside", eligible: true},
		// Landing on the root's own parent leaves the container too, and Clean
		// spells that one place without the trailing separator.
		{name: "reference lands on the root parent", base: "", reference: "../../.."},
		// A rooted base moves the origin to the container root. Reporting no
		// origin instead left later references measured against no container.
		{name: "rooted base measures from the root", base: "/", reference: "../secret"},
		{name: "rooted base descends", base: "/images/", reference: "../../secret"},
		{name: "rooted base stays inside", base: "/", reference: "images/cover.png",
			eligible: true},
		// A trailing dot segment is a step through the tree, not a document
		// name. Dropping it as one spent a level of the base that a reader
		// spends, so the origin stayed a directory deeper than the reader's.
		{name: "base ending in a dot segment", base: "../..", reference: "../outside"},
		{name: "base of one dot segment", base: "..", reference: "../../outside"},
		{name: "dot segment inside the base", base: "a/..", reference: "../../../outside"},
		{name: "base ending in a dot segment stays inside", base: "../..",
			reference: "outside", eligible: true},
		{name: "no base", base: "", reference: "../../outside", eligible: true},
		// A base that descends gives a later reference room to climb, and this
		// one descends by two.
		{name: "descending base grants room", base: "a/b/",
			reference: "../../../../outside", eligible: true},
	}
	for _, tt := range bases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			attribute := ""
			if tt.base != "" {
				attribute = ` xml:base="` + tt.base + `"`
			}
			data := zipBytes(t, validEPUBEntries(
				zipEntry{name: "OPS/content.opf", body: `<package><manifest><item id="c" href="text/c.xhtml"/></manifest><spine><itemref idref="c"/></spine></package>`},
				zipEntry{name: "OPS/text/c.xhtml", body: `<html xmlns="http://www.w3.org/1999/xhtml"` + attribute +
					`><body><img src="` + tt.reference + `"/></body></html>`},
			))
			record := mustInspect(t, bytes.NewReader(data),
				inspectionPolicy(data, "book.epub", "application/epub+zip"))
			assert.Equal(t, tt.eligible, record.Eligible, record.Reason)
		})
	}

	// A manifest href that leaves the container is caught where the package
	// document is scanned, rather than dropped as unresolvable.
	t.Run("manifest href", func(t *testing.T) {
		t.Parallel()
		data := zipBytes(t, validEPUBEntries(
			zipEntry{name: "OPS/content.opf", body: `<package><manifest>` +
				`<item id="c" href="../../outside"/></manifest><spine/></package>`},
		))
		record := mustInspect(t, bytes.NewReader(data),
			inspectionPolicy(data, "book.epub", "application/epub+zip"))
		assert.False(t, record.Eligible)
		assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
	})
}

// A format is inspectable only if detection can confirm it. Macro-enabled
// Office formats have no detector candidate, so routing them into
// container inspection reported malformed input for a well-formed file. Say
// the family is unsupported instead of blaming the document.
func TestInspectReportsUndetectableFormatsAsUnsupported(t *testing.T) {
	t.Parallel()
	data := zipBytes(t, validPPTXEntries())
	for _, spec := range [][2]string{
		{"deck.pptm", "application/vnd.ms-powerpoint.presentation.macroEnabled.12"},
		{"book.xlsm", "application/vnd.ms-excel.sheet.macroEnabled.12"},
	} {
		t.Run(spec[0], func(t *testing.T) {
			t.Parallel()
			record := mustInspect(t, bytes.NewReader(data),
				inspectionPolicy(data, spec[0], spec[1]))
			assert.False(t, record.Eligible)
			assert.Equal(t, media.CapabilityReasonUnboundedFamily, record.Reason)
		})
	}

	// The same bytes under a detectable name stay inspectable.
	record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "deck.pptx",
		"application/vnd.openxmlformats-officedocument.presentationml.presentation"))
	assert.True(t, record.Eligible, record.Reason)
}

// A document type declaration and a stylesheet instruction are rejected for
// what they name, not for existing. Nearly every XHTML document carries a bare
// doctype, and a package-local stylesheet is an ordinary internal reference.
func TestInspectClassifiesPrologueByWhatItNames(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, prologue string
		eligible       bool
	}{
		{name: "bare doctype", prologue: `<!DOCTYPE html>`, eligible: true},
		{name: "standard xhtml 1.1 doctype", prologue: `<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.1//EN" "http://www.w3.org/TR/xhtml11/DTD/xhtml11.dtd">`, eligible: true},
		{name: "standard xhtml 1.1 multiline single-quoted", prologue: "<!DOCTYPE html\n\tPUBLIC '-//W3C//DTD XHTML 1.1//EN'\n  'http://www.w3.org/TR/xhtml11/DTD/xhtml11.dtd'>", eligible: true},
		{name: "standard xhtml 1.0 strict doctype", prologue: `<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.0 Strict//EN" "http://www.w3.org/TR/xhtml1/DTD/xhtml1-strict.dtd">`, eligible: true},
		{name: "standard xhtml 1.0 transitional doctype", prologue: `<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.0 Transitional//EN" "http://www.w3.org/TR/xhtml1/DTD/xhtml1-transitional.dtd">`, eligible: true},
		{name: "standard xhtml 1.0 frameset doctype", prologue: `<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.0 Frameset//EN" "http://www.w3.org/TR/xhtml1/DTD/xhtml1-frameset.dtd">`, eligible: true},
		{name: "standard xhtml basic 1.1 doctype", prologue: `<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML Basic 1.1//EN" "http://www.w3.org/TR/xhtml-basic/xhtml-basic11.dtd">`, eligible: true},
		{name: "standard xhtml rdfa 1.0 doctype", prologue: `<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML+RDFa 1.0//EN" "http://www.w3.org/MarkUp/DTD/xhtml-rdfa-1.dtd">`, eligible: true},
		{name: "standard doctype with internal subset", prologue: `<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.1//EN" "http://www.w3.org/TR/xhtml11/DTD/xhtml11.dtd" [<!ENTITY a "b">]>`},
		{name: "standard doctype with wrong system id", prologue: `<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.1//EN" "https://example.invalid/xhtml11.dtd">`},
		{name: "standard doctype with wrong root", prologue: `<!DOCTYPE other PUBLIC "-//W3C//DTD XHTML 1.1//EN" "http://www.w3.org/TR/xhtml11/DTD/xhtml11.dtd">`},
		{name: "standard system-only doctype", prologue: `<!DOCTYPE html SYSTEM "http://www.w3.org/TR/xhtml11/DTD/xhtml11.dtd">`},
		{name: "system doctype", prologue: `<!DOCTYPE html SYSTEM "https://example.invalid/x.dtd">`},
		{name: "public doctype", prologue: `<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.1//EN" "x.dtd">`},
		{name: "internal subset", prologue: `<!DOCTYPE html [<!ENTITY a "b">]>`},
		{name: "local stylesheet", prologue: `<?xml-stylesheet type="text/css" href="style.css"?>`, eligible: true},
		{name: "parent stylesheet", prologue: `<?xml-stylesheet href="../styles/main.css"?>`, eligible: true},
		{name: "external stylesheet", prologue: `<?xml-stylesheet href="https://example.invalid/book.css"?>`},
		{name: "escaping stylesheet", prologue: `<?xml-stylesheet href="../../../../etc/passwd"?>`},
		{name: "stylesheet without href", prologue: `<?xml-stylesheet type="text/css"?>`},
		// A consumer discards the whitespace before deciding what the value
		// names. Reading the unstripped text kept url.Parse from seeing a
		// scheme, so a leading space turned a scheme into an ordinary name.
		{name: "scheme behind a space", prologue: `<?xml-stylesheet href=" file:/etc/passwd"?>`},
		{name: "scheme behind a tab", prologue: `<?xml-stylesheet href="	https://example.invalid/x.css"?>`},
		{name: "space before a local href",
			prologue: `<?xml-stylesheet href=" style.css"?>`, eligible: true},
		// A decoy inside an earlier value must not steer the scan, and a second
		// href must not hide behind the first.
		{name: "decoy href in another value",
			prologue: `<?xml-stylesheet alt=" href='style.css'" href="https://example.invalid/x.css"?>`},
		{name: "repeated href",
			prologue: `<?xml-stylesheet href="style.css" href="https://example.invalid/x.css"?>`},
		{name: "href text inside a value is not an href",
			prologue: `<?xml-stylesheet type="href='https://example.invalid/x.css'" href="style.css"?>`,
			eligible: true},
		{name: "unparsable instruction", prologue: `<?xml-stylesheet href=style.css?>`},
		// A local href read before the syntax breaks proves nothing about what
		// follows it, so an instruction that cannot be parsed is unresolvable.
		{name: "syntax breaks after a local href",
			prologue: `<?xml-stylesheet href="style.css" alternate=yes?>`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			data := zipBytes(t, validEPUBEntries(
				zipEntry{name: "OPS/content.opf", body: `<package><manifest><item id="c" href="text/c.xhtml"/></manifest><spine><itemref idref="c"/></spine></package>`},
				zipEntry{name: "OPS/text/c.xhtml", body: tt.prologue +
					`<html xmlns="http://www.w3.org/1999/xhtml"><body/></html>`},
				zipEntry{name: "OPS/text/style.css", body: "body{}"},
				zipEntry{name: "OPS/styles/main.css", body: "body{}"},
			))
			record := mustInspect(t, bytes.NewReader(data),
				inspectionPolicy(data, "book.epub", "application/epub+zip"))
			assert.Equal(t, tt.eligible, record.Eligible, record.Reason)
			if !tt.eligible {
				assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
			}
		})
	}
}

func TestInspectEPUBLinksAndEPUB2Doctypes(t *testing.T) {
	t.Parallel()
	t.Run("passive links", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name, body string
			eligible   bool
		}{
			{"https anchor", `<a href="https://example.invalid/book">Publisher</a>`, true},
			{"http anchor with spaces", `<a href="  http://example.invalid/book  ">Publisher</a>`, true},
			{"mailto anchor", `<a href="mailto:info@example.invalid">Contact</a>`, true},
			{"area https link", `<map name="m"><area href="https://example.invalid/map" alt="Map"/></map>`, true},
			{"local anchor", `<a href="chapter2.xhtml#sec">Next</a>`, true},
			{"svg https anchor", `<svg xmlns="http://www.w3.org/2000/svg"><a href="https://example.invalid/art"><text>Art</text></a></svg>`, true},
			{"svg xlink anchor", `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink"><a xlink:href="https://example.invalid/art" xlink:actuate="onRequest"><text>Art</text></a></svg>`, true},
			{"svg xlink onload rejected", `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink"><a xlink:href="https://example.invalid/art" xlink:actuate="onLoad"><text>Art</text></a></svg>`, false},
			{"anchor file scheme rejected", `<a href="file:///etc/passwd">Secret</a>`, false},
			{"anchor javascript rejected", `<a href="javascript:alert(1)">Script</a>`, false},
			{"anchor userinfo rejected", `<a href="https://user-a@example.invalid/">Auth</a>`, false},
			{"anchor protocol-relative rejected", `<a href="//example.invalid/x">Proto</a>`, false},
			{"anchor unc rejected", `<a href="\\example.invalid\share\file">UNC</a>`, false},
			{"anchor archive escape rejected", `<a href="../../outside">Escape</a>`, false},
			{"anchor ping rejected", `<a href="https://example.invalid/" ping="https://example.invalid/ping">Ping</a>`, false},
			{"anchor ping multi-target rejected", `<a href="https://example.invalid/" ping="local.html https://example.invalid/ping">Ping</a>`, false},
			{"anchor src rejected", `<a href="https://example.invalid/" src="https://example.invalid/t.png">Track</a>`, false},
			{"link stylesheet rejected", `<link rel="stylesheet" href="https://example.invalid/a.css"/>`, false},
			{"non-xhtml anchor rejected", `<a xmlns="urn:example" href="https://example.invalid/">Foreign</a>`, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				data := zipBytes(t, validEPUBEntries(
					zipEntry{name: "OPS/content.opf", body: `<package><manifest><item id="c" href="c.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="c"/></spine></package>`},
					zipEntry{name: "OPS/c.xhtml", body: `<html xmlns="http://www.w3.org/1999/xhtml"><body>` + tc.body + `</body></html>`},
				))
				record := mustInspect(t, bytes.NewReader(data),
					inspectionPolicy(data, "book.epub", "application/epub+zip"))
				assert.Equal(t, tc.eligible, record.Eligible, "%s: %s", tc.name, record.Reason)
				if !tc.eligible {
					assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
				}
			})
		}
	})

	t.Run("epub2 ncx and svg doctypes", func(t *testing.T) {
		t.Parallel()
		data := zipBytes(t, validEPUBEntries(
			zipEntry{name: "OPS/content.opf", body: `<package version="2.0" xmlns="http://www.idpf.org/2007/opf"><manifest><item id="ncx" href="toc.ncx" media-type="application/x-dtbncx+xml"/><item id="c" href="c.xhtml" media-type="application/xhtml+xml"/><item id="art" href="art.svg" media-type="image/svg+xml"/></manifest><spine toc="ncx"><itemref idref="c"/></spine></package>`},
			zipEntry{name: "OPS/toc.ncx", body: `<!DOCTYPE ncx PUBLIC "-//NISO//DTD ncx 2005-1//EN" "http://www.daisy.org/z3986/2005/ncx-2005-1.dtd"><ncx version="2005-1" xmlns="http://www.daisy.org/z3986/2005/ncx/"><navMap/></ncx>`},
			zipEntry{name: "OPS/c.xhtml", body: `<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.1//EN" "http://www.w3.org/TR/xhtml11/DTD/xhtml11.dtd"><html xmlns="http://www.w3.org/1999/xhtml"><body><p>Hello&nbsp;&mdash; <a href="https://example.invalid/info">world</a></p></body></html>`},
			zipEntry{name: "OPS/art.svg", body: `<!DOCTYPE svg PUBLIC "-//W3C//DTD SVG 1.1//EN" "http://www.w3.org/Graphics/SVG/1.1/DTD/svg11.dtd"><svg xmlns="http://www.w3.org/2000/svg"/>`},
		))
		record := mustInspect(t, bytes.NewReader(data),
			inspectionPolicy(data, "book.epub", "application/epub+zip"))
		assert.True(t, record.Eligible, record.Reason)
	})

	t.Run("duplicate, misplaced, or root-mismatched standard doctypes rejected", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name, body string
		}{
			{"duplicate", `<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.1//EN" "http://www.w3.org/TR/xhtml11/DTD/xhtml11.dtd"><!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.1//EN" "http://www.w3.org/TR/xhtml11/DTD/xhtml11.dtd"><html xmlns="http://www.w3.org/1999/xhtml"><body/></html>`},
			{"after root", `<html xmlns="http://www.w3.org/1999/xhtml"><body/></html><!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.1//EN" "http://www.w3.org/TR/xhtml11/DTD/xhtml11.dtd">`},
			{"inside root", `<html xmlns="http://www.w3.org/1999/xhtml"><body><!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.1//EN" "http://www.w3.org/TR/xhtml11/DTD/xhtml11.dtd"></body></html>`},
			{"root mismatch", `<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.1//EN" "http://www.w3.org/TR/xhtml11/DTD/xhtml11.dtd"><svg xmlns="http://www.w3.org/2000/svg"/>`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				data := zipBytes(t, validEPUBEntries(
					zipEntry{name: "OPS/content.opf", body: `<package><manifest><item id="c" href="c.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="c"/></spine></package>`},
					zipEntry{name: "OPS/c.xhtml", body: tc.body},
				))
				record := mustInspect(t, bytes.NewReader(data),
					inspectionPolicy(data, "book.epub", "application/epub+zip"))
				assert.False(t, record.Eligible)
				assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
			})
		}
	})

	t.Run("opf rejects standard doctype and anchor", func(t *testing.T) {
		t.Parallel()
		for _, body := range []string{
			`<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.1//EN" "http://www.w3.org/TR/xhtml11/DTD/xhtml11.dtd"><package><manifest/><spine/></package>`,
			`<package><manifest/><spine/><a xmlns="http://www.w3.org/1999/xhtml" href="https://example.invalid/"/></package>`,
		} {
			data := zipBytes(t, validEPUBEntries(zipEntry{name: "OPS/content.opf", body: body}))
			record := mustInspect(t, bytes.NewReader(data),
				inspectionPolicy(data, "book.epub", "application/epub+zip"))
			assert.False(t, record.Eligible)
			assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
		}
	})

	t.Run("ooxml still rejects standard xhtml doctype", func(t *testing.T) {
		t.Parallel()
		data := zipBytes(t, validPPTXEntries(zipEntry{
			name: "ppt/slides/slide1.xml",
			body: `<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.1//EN" "http://www.w3.org/TR/xhtml11/DTD/xhtml11.dtd"><sld xmlns="http://schemas.openxmlformats.org/presentationml/2006/main"/>`,
		}))
		record := mustInspect(t, bytes.NewReader(data),
			inspectionPolicy(data, "deck.pptx", "application/vnd.openxmlformats-officedocument.presentationml.presentation"))
		assert.False(t, record.Eligible)
		assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
	})
}

// A reader interprets an EPUB resource by its declared media type, so a
// neutral filename must not decide whether the resource is inspected.
func TestInspectFollowsEPUBDeclaredMediaTypes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, href, entry, mediaType, body string
	}{
		{
			name: "XHTML", href: "chapter.dat", entry: "chapter.dat", mediaType: "application/xhtml+xml",
			body: `<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="https://example.invalid/t.png"/></body></html>`,
		},
		{
			name: "SVG", href: "art.bin", entry: "art.bin", mediaType: "image/svg+xml",
			body: `<svg xmlns="http://www.w3.org/2000/svg"><image href="https://example.invalid/i.png"/></svg>`,
		},
		{
			name: "CSS", href: "style.res", entry: "style.res", mediaType: "text/css",
			body: `body { background: url(https://example.invalid/p.png) }`,
		},
		{
			// A query or fragment names the same archive entry.
			name: "XHTML with query", href: "chapter.dat?v=1", entry: "chapter.dat",
			mediaType: "application/xhtml+xml",
			body:      `<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="https://example.invalid/t.png"/></body></html>`,
		},
		{
			// A parameter does not change how a reader reads the resource.
			name: "XHTML with charset", href: "chapter.dat", entry: "chapter.dat",
			mediaType: "application/xhtml+xml; charset=utf-8",
			body:      `<html xmlns="http://www.w3.org/1999/xhtml"><body><img src="https://example.invalid/t.png"/></body></html>`,
		},
		{
			name: "CSS with charset", href: "style.res", entry: "style.res",
			mediaType: " Text/CSS ; charset=UTF-8 ",
			body:      `body { background: url(https://example.invalid/p.png) }`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			data := zipBytes(t, validEPUBEntries(
				zipEntry{name: "OPS/content.opf", body: `<package><manifest><item id="c" href="` +
					tt.href + `" media-type="` + tt.mediaType + `"/></manifest><spine><itemref idref="c"/></spine></package>`},
				zipEntry{name: "OPS/" + tt.entry, body: tt.body},
			))
			record := mustInspect(t, bytes.NewReader(data),
				inspectionPolicy(data, "book.epub", "application/epub+zip"))
			assert.False(t, record.Eligible)
			assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
		})
	}
}

// A consumer parses an OOXML part by the type [Content_Types].xml declares,
// and an EPUB container may declare more than one rendition.
func TestInspectFollowsDeclaredContainerParts(t *testing.T) {
	t.Parallel()

	t.Run("OOXML declared part", func(t *testing.T) {
		t.Parallel()
		contentTypes := `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
			`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` +
			`<Override PartName="/xl/report.bin" ContentType="application/xml"/></Types>`
		data := zipBytes(t, []zipEntry{
			{name: "[Content_Types].xml", body: contentTypes},
			{name: "xl/workbook.xml", body: `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"/>`},
			{name: "xl/report.bin", body: `<root><img src="https://example.invalid/t.png"/></root>`},
		})
		record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "book.xlsx",
			"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"))
		assert.False(t, record.Eligible)
		assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
	})

	// A relationship target resolves from the part the relationship describes,
	// not from the _rels directory holding the file. Real packages point from
	// xl/_rels and xl/worksheets/_rels at siblings of their source part.
	relationships := []struct {
		name, entry, target string
		eligible            bool
	}{
		{name: "workbook rels sibling", entry: "xl/_rels/workbook.xml.rels",
			target: "worksheets/sheet1.xml", eligible: true},
		{name: "sheet rels parent", entry: "xl/worksheets/_rels/sheet1.xml.rels",
			target: "../media/image1.png", eligible: true},
		{name: "workbook rels escapes", entry: "xl/_rels/workbook.xml.rels",
			target: "../../outside"},
		{name: "sheet rels escapes", entry: "xl/worksheets/_rels/sheet1.xml.rels",
			target: "../../../outside"},
	}
	for _, tt := range relationships {
		t.Run("relationship origin "+tt.name, func(t *testing.T) {
			t.Parallel()
			data := zipBytes(t, validXLSXEntries(zipEntry{name: tt.entry,
				body: `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
					`<Relationship Id="r1" Target="` + tt.target + `" Type="http://example.test/t"/></Relationships>`}))
			record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "book.xlsx",
				"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"))
			assert.Equal(t, tt.eligible, record.Eligible, record.Reason)
		})
	}

	// Readers disagree about whether xml:base applies to a manifest item, so a
	// resource is declared at every path one of them may resolve it to. The
	// declaration for an absent path is inert; a missing one would leave a
	// reachable resource unscanned.
	// A rooted base names its directory from the container root rather than
	// from the package directory, and is the spelling that used to leave the
	// item declared nowhere at all.
	manifestTargets := map[string]string{
		"../other/": "other/chapter.dat",
		"other/":    "OPS/other/chapter.dat",
		"/other/":   "other/chapter.dat",
		"/":         "chapter.dat",
	}
	for base, target := range manifestTargets {
		t.Run("manifest xml:base "+base, func(t *testing.T) {
			t.Parallel()
			data := zipBytes(t, validEPUBEntries(
				zipEntry{name: "OPS/content.opf", body: `<package xml:base="` + base + `"><manifest>` +
					`<item id="c" href="chapter.dat" media-type="application/xhtml+xml"/>` +
					`</manifest><spine><itemref idref="c"/></spine></package>`},
				zipEntry{name: target, body: `<html xmlns="http://www.w3.org/1999/xhtml"><body>` +
					`<img src="https://example.invalid/t.png"/></body></html>`},
			))
			record := mustInspect(t, bytes.NewReader(data),
				inspectionPolicy(data, "book.epub", "application/epub+zip"))
			assert.False(t, record.Eligible)
			assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
		})
	}

	// XML names are case-sensitive, so "xml:Base" is not xml:base and states
	// nothing. Honouring it applied a base no renderer applies: one that
	// descends gave every later reference room to climb that it does not have.
	for _, spelling := range []struct {
		attribute string
		eligible  bool
	}{
		{attribute: `xml:base="images/"`, eligible: true},
		{attribute: `xml:Base="images/"`},
		{attribute: `xml:BASE="images/"`},
	} {
		t.Run("base attribute "+spelling.attribute, func(t *testing.T) {
			t.Parallel()
			data := zipBytes(t, validEPUBEntries(
				zipEntry{name: "OPS/content.opf", body: `<package><manifest>` +
					`<item id="c" href="text/c.xhtml" media-type="application/xhtml+xml"/>` +
					`</manifest><spine><itemref idref="c"/></spine></package>`},
				zipEntry{name: "OPS/text/c.xhtml", body: `<html xmlns="http://www.w3.org/1999/xhtml" ` +
					spelling.attribute + `><body><img src="../../../secret"/></body></html>`},
			))
			record := mustInspect(t, bytes.NewReader(data),
				inspectionPolicy(data, "book.epub", "application/epub+zip"))
			assert.Equal(t, spelling.eligible, record.Eligible, record.Reason)
		})
	}

	// A manifest href is reduced the way a consumer reduces it before resolving.
	// Matching the unreduced text meant an item spelled with whitespace or a
	// backslash named no entry, so the resource it declares was left undeclared
	// and inspected by its file name.
	for _, href := range []string{" text/chapter.dat ", `text\chapter.dat`, "text/./chapter.dat"} {
		t.Run("manifest href "+href, func(t *testing.T) {
			t.Parallel()
			data := zipBytes(t, validEPUBEntries(
				zipEntry{name: "OPS/content.opf", body: `<package><manifest>` +
					`<item id="c" href="` + href + `" media-type="application/xhtml+xml"/>` +
					`</manifest><spine><itemref idref="c"/></spine></package>`},
				zipEntry{name: "OPS/text/chapter.dat", body: `<html xmlns="http://www.w3.org/1999/xhtml">` +
					`<body><img src="https://example.invalid/t.png"/></body></html>`},
			))
			record := mustInspect(t, bytes.NewReader(data),
				inspectionPolicy(data, "book.epub", "application/epub+zip"))
			assert.False(t, record.Eligible)
			assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
		})
	}

	// A reader may honour any prefix of the base chain, so every step it can
	// stop at is a place the item resolves to. Recording only the two ends left
	// the steps between them declared nowhere.
	for _, target := range []string{
		"OPS/chapter.dat", "OPS/a/chapter.dat", "OPS/a/b/chapter.dat", "OPS/a/b/c/chapter.dat",
	} {
		t.Run("manifest base chain "+target, func(t *testing.T) {
			t.Parallel()
			data := zipBytes(t, validEPUBEntries(
				zipEntry{name: "OPS/content.opf", body: `<package xml:base="a/">` +
					`<manifest xml:base="b/"><item id="c" href="chapter.dat" ` +
					`media-type="application/xhtml+xml" xml:base="c/"/>` +
					`</manifest><spine><itemref idref="c"/></spine></package>`},
				zipEntry{name: target, body: `<html xmlns="http://www.w3.org/1999/xhtml"><body>` +
					`<img src="https://example.invalid/t.png"/></body></html>`},
			))
			record := mustInspect(t, bytes.NewReader(data),
				inspectionPolicy(data, "book.epub", "application/epub+zip"))
			assert.False(t, record.Eligible)
			assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
		})
	}

	// The package directory stays in use, so an item without any base still
	// resolves the way it always did.
	t.Run("manifest without xml:base", func(t *testing.T) {
		t.Parallel()
		data := zipBytes(t, validEPUBEntries(
			zipEntry{name: "OPS/content.opf", body: `<package><manifest>` +
				`<item id="c" href="chapter.dat" media-type="application/xhtml+xml"/>` +
				`</manifest><spine><itemref idref="c"/></spine></package>`},
			zipEntry{name: "OPS/chapter.dat", body: `<html xmlns="http://www.w3.org/1999/xhtml"><body>` +
				`<img src="https://example.invalid/t.png"/></body></html>`},
		))
		record := mustInspect(t, bytes.NewReader(data),
			inspectionPolicy(data, "book.epub", "application/epub+zip"))
		assert.False(t, record.Eligible)
		assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
	})

	// An absolute manifest href names the container root. Joining it with the
	// package directory pointed the declaration at a different entry and left
	// the real one undeclared and unscanned.
	t.Run("absolute manifest href", func(t *testing.T) {
		t.Parallel()
		data := zipBytes(t, validEPUBEntries(
			zipEntry{name: "OPS/content.opf", body: `<package><manifest>` +
				`<item id="c" href="/chapter.dat" media-type="application/xhtml+xml"/>` +
				`</manifest><spine><itemref idref="c"/></spine></package>`},
			zipEntry{name: "chapter.dat", body: `<html xmlns="http://www.w3.org/1999/xhtml"><body>` +
				`<img src="https://example.invalid/t.png"/></body></html>`},
		))
		record := mustInspect(t, bytes.NewReader(data),
			inspectionPolicy(data, "book.epub", "application/epub+zip"))
		assert.False(t, record.Eligible)
		assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
	})

	// A part name is a URI path, so a consumer resolves its escapes and its dot
	// segments before matching. A spelling that matched no entry left the part
	// undeclared and inspected only by its filename.
	for _, partName := range []string{"/xl/re%70ort.bin", "/xl/./report.bin", "/xl/media/../report.bin",
		// The separator marking the package root may itself be encoded.
		"%2Fxl%2Freport.bin", "%2fxl/report.bin"} {
		t.Run("OOXML part name "+partName, func(t *testing.T) {
			t.Parallel()
			contentTypes := `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
				`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` +
				`<Override PartName="` + partName + `" ContentType="application/xml"/></Types>`
			data := zipBytes(t, []zipEntry{
				{name: "[Content_Types].xml", body: contentTypes},
				{name: "xl/workbook.xml", body: `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"/>`},
				{name: "xl/report.bin", body: `<root><img src="https://example.invalid/t.png"/></root>`},
			})
			record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "book.xlsx",
				"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"))
			assert.False(t, record.Eligible)
			assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
		})
	}

	// A part named by two Overrides is declared twice. The package is invalid
	// either way and consumers need not agree on which one wins, so the part is
	// inspected under both: keeping only the last let a second declaration of
	// "opaque" hide a part that a consumer taking the first reads as markup.
	for _, order := range [][2]string{
		{"application/xml", "application/octet-stream"},
		{"application/octet-stream", "application/xml"},
	} {
		t.Run("conflicting OOXML declarations "+order[0], func(t *testing.T) {
			t.Parallel()
			contentTypes := `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
				`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` +
				`<Override PartName="/xl/report.bin" ContentType="` + order[0] + `"/>` +
				`<Override PartName="/xl/report.bin" ContentType="` + order[1] + `"/></Types>`
			data := zipBytes(t, []zipEntry{
				{name: "[Content_Types].xml", body: contentTypes},
				{name: "xl/workbook.xml", body: `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"/>`},
				{name: "xl/report.bin", body: `<root><img src="https://example.invalid/t.png"/></root>`},
			})
			record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "book.xlsx",
				"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"))
			assert.False(t, record.Eligible)
			assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
		})
	}

	// Two Defaults may claim one extension, the same way two Overrides may claim
	// one part, and with the same consequence if only the last is kept.
	for _, order := range [][2]string{
		{"application/xml", "image/png"},
		{"image/png", "application/xml"},
	} {
		t.Run("conflicting OOXML defaults "+order[0], func(t *testing.T) {
			t.Parallel()
			contentTypes := `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
				`<Default Extension="bin" ContentType="` + order[0] + `"/>` +
				`<Default Extension="bin" ContentType="` + order[1] + `"/>` +
				`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/></Types>`
			data := zipBytes(t, []zipEntry{
				{name: "[Content_Types].xml", body: contentTypes},
				{name: "xl/workbook.xml", body: `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"/>`},
				{name: "xl/report.bin", body: `<root><img src="https://example.invalid/t.png"/></root>`},
			})
			record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "book.xlsx",
				"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"))
			assert.False(t, record.Eligible)
			assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
		})
	}

	// An Override still replaces the Default for its part, so a part its
	// extension declares as markup is not inspected when the Override says
	// otherwise and nothing else declares it.
	t.Run("Override replaces the Default", func(t *testing.T) {
		t.Parallel()
		contentTypes := `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
			`<Default Extension="bin" ContentType="application/xml"/>` +
			`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` +
			`<Override PartName="/xl/report.bin" ContentType="image/png"/></Types>`
		data := zipBytes(t, []zipEntry{
			{name: "[Content_Types].xml", body: contentTypes},
			{name: "xl/workbook.xml", body: `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"/>`},
			{name: "xl/report.bin", body: `<root><img src="https://example.invalid/t.png"/></root>`},
		})
		record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "book.xlsx",
			"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"))
		assert.True(t, record.Eligible, record.Reason)
	})

	t.Run("second EPUB rootfile", func(t *testing.T) {
		t.Parallel()
		container := `<container xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles>` +
			`<rootfile full-path="OPS/content.opf"/><rootfile full-path="OPS/alt.dat"/></rootfiles></container>`
		data := zipBytes(t, []zipEntry{
			{name: "mimetype", body: "application/epub+zip"},
			{name: "META-INF/container.xml", body: container},
			{name: "OPS/content.opf", body: `<package><manifest><item id="a" href="a.xhtml"/></manifest><spine><itemref idref="a"/></spine></package>`},
			{name: "OPS/a.xhtml", body: `<html xmlns="http://www.w3.org/1999/xhtml"><body/></html>`},
			{name: "OPS/alt.dat", body: `<package><manifest><item id="b" href="https://example.invalid/b.xhtml"/></manifest><spine><itemref idref="b"/></spine></package>`},
		})
		record := mustInspect(t, bytes.NewReader(data),
			inspectionPolicy(data, "book.epub", "application/epub+zip"))
		assert.False(t, record.Eligible)
		assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
	})

	// Renditions can declare the same entry differently, and each declaration
	// decides how some reader reads those bytes. Inspection has to satisfy every
	// one of them, whatever order the container lists them in.
	conflicts := [][2]string{
		{"application/xhtml+xml", "image/png"},
		{"image/png", "application/xhtml+xml"},
		{"text/css", "application/xhtml+xml"},
		{"application/xhtml+xml", "text/css"},
	}
	for _, declarations := range conflicts {
		t.Run("conflicting EPUB declarations "+declarations[0]+" then "+declarations[1], func(t *testing.T) {
			t.Parallel()
			container := `<container xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles>` +
				`<rootfile full-path="OPS/content.opf"/><rootfile full-path="OPS/alt.opf"/></rootfiles></container>`
			manifest := func(mediaType string) string {
				return `<package><manifest><item id="c" href="chapter.dat" media-type="` + mediaType +
					`"/></manifest><spine><itemref idref="c"/></spine></package>`
			}
			data := zipBytes(t, []zipEntry{
				{name: "mimetype", body: "application/epub+zip"},
				{name: "META-INF/container.xml", body: container},
				{name: "OPS/content.opf", body: manifest(declarations[0])},
				{name: "OPS/alt.opf", body: manifest(declarations[1])},
				{name: "OPS/chapter.dat", body: `<html xmlns="http://www.w3.org/1999/xhtml">` +
					`<body><img src="https://example.invalid/t.png"/></body></html>`},
			})
			record := mustInspect(t, bytes.NewReader(data),
				inspectionPolicy(data, "book.epub", "application/epub+zip"))
			assert.False(t, record.Eligible)
			assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
		})
	}
}

// ODF states each part's type in META-INF/manifest.xml rather than in
// [Content_Types].xml. Reading only the OOXML and EPUB declarations left an ODF
// part classified by its file name, so markup under a neutral name went unread.
func TestInspectFollowsODFManifestDeclarations(t *testing.T) {
	t.Parallel()
	const drawing = `<svg xmlns="http://www.w3.org/2000/svg">` +
		`<image href="https://example.invalid/t.png"/></svg>`
	odf := func(entryName, declaredPath, declaredType, body string) []zipEntry {
		declaration := ""
		if declaredPath != "" {
			declaration = `<manifest:file-entry manifest:full-path="` + declaredPath +
				`" manifest:media-type="` + declaredType + `"/>`
		}
		return []zipEntry{
			{name: "mimetype", body: "application/vnd.oasis.opendocument.spreadsheet"},
			{name: "META-INF/manifest.xml", body: `<manifest:manifest ` +
				`xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0">` +
				declaration + `</manifest:manifest>`},
			{name: "content.xml", body: `<office:document-content ` +
				`xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0">` +
				`<office:body><office:spreadsheet/></office:body></office:document-content>`},
			{name: entryName, body: body},
		}
	}
	cases := []struct {
		name, entry, declaredPath, declaredType, body string
		eligible                                      bool
	}{
		{name: "neutral name declared as markup", entry: "Pictures/image.dat",
			declaredPath: "Pictures/image.dat", declaredType: "image/svg+xml", body: drawing},
		{name: "encoded declaration names the part", entry: "Pictures/a b.dat",
			declaredPath: "Pictures/a%20b.dat", declaredType: "image/svg+xml", body: drawing},
		// A part name is a URI path, so a consumer resolves its dot segments
		// before matching. A spelling that matched no entry left the part
		// undeclared and inspected only by its filename.
		{name: "dot segment inside the declaration", entry: "Pictures/image.dat",
			declaredPath: "Pictures/./image.dat", declaredType: "image/svg+xml", body: drawing},
		{name: "declaration rooted by a dot segment", entry: "Pictures/image.dat",
			declaredPath: "./Pictures/image.dat", declaredType: "image/svg+xml", body: drawing},
		// Nothing declares it as markup, so its name decides, as it always did.
		{name: "undeclared neutral name", entry: "Pictures/image.dat",
			body: drawing, eligible: true},
		// A declaration that is not markup must not pull an entry into markup
		// inspection, or every stored image would be parsed as XML.
		{name: "declared as an image", entry: "Pictures/image.png",
			declaredPath: "Pictures/image.png", declaredType: "image/png",
			body: "\x89PNG\r\n\x1a\n", eligible: true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			data := zipBytes(t, odf(tt.entry, tt.declaredPath, tt.declaredType, tt.body))
			record := mustInspect(t, bytes.NewReader(data),
				inspectionPolicy(data, "sheet.ods",
					"application/vnd.oasis.opendocument.spreadsheet"))
			assert.Equal(t, tt.eligible, record.Eligible, record.Reason)
		})
	}
}

// A part counts toward its semantic limit because of what it is, so a
// worksheet or slide parked outside the conventional path still counts.
func TestInspectCountsDeclaredOOXMLParts(t *testing.T) {
	t.Parallel()
	const worksheetType = "application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"
	const slideType = "application/vnd.openxmlformats-officedocument.presentationml.slide+xml"

	t.Run("worksheet", func(t *testing.T) {
		t.Parallel()
		sheet := `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">` +
			`<c/><c/><c/><c/><c/></worksheet>`
		data := zipBytes(t, []zipEntry{
			{name: "[Content_Types].xml", body: `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
				`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` +
				`<Override PartName="/parts/data.bin" ContentType="` + worksheetType + `"/></Types>`},
			{name: "xl/workbook.xml", body: `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"/>`},
			{name: "parts/data.bin", body: sheet},
		})
		policy := inspectionPolicy(data, "book.xlsx",
			"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
		policy.MaxCells = 4
		record := mustInspect(t, bytes.NewReader(data), policy)
		assert.Equal(t, int64(1), record.Measurements.Sheets)
		assert.Equal(t, int64(5), record.Measurements.Cells)
		assert.Equal(t, media.CapabilityReasonSemanticUnits, record.Reason)
	})

	// A declaration settles the type in both directions, so a part sitting under
	// a conventional path is not a worksheet when the package says otherwise.
	// Excel writes per-sheet relationship parts under that same prefix, and
	// counting those as sheets overstates a genuine workbook.
	t.Run("declaration outranks the path", func(t *testing.T) {
		t.Parallel()
		data := zipBytes(t, []zipEntry{
			{name: "[Content_Types].xml", body: `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
				`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>` +
				`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` +
				`<Override PartName="/xl/worksheets/sheet1.xml" ContentType="` + worksheetType + `"/>` +
				`<Override PartName="/xl/worksheets/notes.xml" ContentType="application/vnd.openxmlformats-officedocument.oleObject"/></Types>`},
			{name: "xl/workbook.xml", body: `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"/>`},
			{name: "xl/worksheets/sheet1.xml", body: `<worksheet><c/></worksheet>`},
			{name: "xl/worksheets/notes.xml", body: `<notes/>`},
			{name: "xl/worksheets/_rels/sheet1.xml.rels", body: `<Relationships/>`},
		})
		record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "book.xlsx",
			"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"))
		require.True(t, record.Eligible, record.Reason)
		assert.Equal(t, int64(1), record.Measurements.Sheets)
	})

	// Unlike EPUB renditions, which each state a valid reading, an OOXML
	// Override states the single content type for that part and replaces the
	// Default its extension would otherwise carry.
	t.Run("override replaces default", func(t *testing.T) {
		t.Parallel()
		data := zipBytes(t, []zipEntry{
			{name: "[Content_Types].xml", body: `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
				`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` +
				`<Default Extension="bin" ContentType="` + worksheetType + `"/>` +
				`<Override PartName="/parts/data.bin" ContentType="application/vnd.openxmlformats-officedocument.oleObject"/></Types>`},
			{name: "xl/workbook.xml", body: `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"/>`},
			{name: "parts/data.bin", body: "opaque"},
		})
		record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "book.xlsx",
			"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"))
		require.True(t, record.Eligible, record.Reason)
		assert.Equal(t, int64(0), record.Measurements.Sheets)
	})

	t.Run("slide", func(t *testing.T) {
		t.Parallel()
		slide := `<sld xmlns="http://schemas.openxmlformats.org/presentationml/2006/main"/>`
		data := zipBytes(t, []zipEntry{
			{name: "[Content_Types].xml", body: `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
				`<Override PartName="/ppt/presentation.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"/>` +
				`<Override PartName="/parts/one.bin" ContentType="` + slideType + `"/>` +
				`<Override PartName="/parts/two.bin" ContentType="` + slideType + `"/></Types>`},
			{name: "ppt/presentation.xml", body: `<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"/>`},
			{name: "parts/one.bin", body: slide},
			{name: "parts/two.bin", body: slide},
		})
		policy := inspectionPolicy(data, "deck.pptx",
			"application/vnd.openxmlformats-officedocument.presentationml.presentation")
		policy.MaxSlides = 1
		record := mustInspect(t, bytes.NewReader(data), policy)
		assert.Equal(t, int64(2), record.Measurements.Slides)
		assert.Equal(t, media.CapabilityReasonSemanticUnits, record.Reason)
	})
}

// Treating every unlisted attribute as a locator must not reject the
// vocabulary URIs and colon-bearing values that ordinary documents carry.
func TestInspectAcceptsVocabularyAttributeValues(t *testing.T) {
	t.Parallel()
	sheet := `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">` +
		`<dimension ref="A1:C3"/><c/></worksheet>`
	// A one-letter prefix is only a drive when a path separator follows it, and
	// a relationship target may name an absolute part inside the package.
	relationships := `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Target="worksheets/sheet1.xml" ` +
		`Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet"/>` +
		`<Relationship Id="rId2" Target="/xl/styles.xml" Type="http://example.test/styles" name="c:notes"/>` +
		`</Relationships>`
	data := zipBytes(t, validXLSXEntries(
		zipEntry{name: "xl/worksheets/sheet1.xml", body: sheet},
		zipEntry{name: "xl/_rels/workbook.xml.rels", body: relationships},
	))
	record := mustInspect(t, bytes.NewReader(data),
		inspectionPolicy(data, "book.xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"))
	require.True(t, record.Eligible, record.Reason)

	chapter := `<html xmlns="http://www.w3.org/1999/xhtml" xml:base="../Images/"><head>` +
		`<meta property="dcterms:modified" content="2026-01-01T00:00:00Z"/>` +
		`<meta property="formula" content="\frac{1}{2}"/>` +
		`<meta property="coverage" content="100% cover"/>` +
		// MathML alt text is commonly TeX, which is full of backslashes.
		`<math xmlns="http://www.w3.org/1998/Math/MathML" alttext="\left(\frac{a}{b}\right)"><mi>x</mi></math>` +
		`<style>body { background: url(../Images/cover.png) }</style></head>` +
		`<body><p style="opacity: 0%">text</p></body></html>`
	data = zipBytes(t, validEPUBEntries(
		zipEntry{name: "OPS/content.opf", body: `<package><manifest><item id="chapter" href="chapter.xhtml"/></manifest><spine><itemref idref="chapter"/></spine></package>`},
		zipEntry{name: "OPS/chapter.xhtml", body: chapter},
		zipEntry{name: "OPS/Images/cover.png", body: "png"},
	))
	record = mustInspect(t, bytes.NewReader(data),
		inspectionPolicy(data, "book.epub", "application/epub+zip"))
	require.True(t, record.Eligible, record.Reason)
}

func TestInspectResolvesEPUBCSSReferences(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, stylesheet string
		eligible         bool
	}{
		{name: "relative asset", stylesheet: `body { background: url(../Images/cover.png) }`, eligible: true},
		{name: "escaped relative asset", stylesheet: `body { background: u\72l( "../Images/cover.png" ) }`, eligible: true},
		{name: "relative import", stylesheet: `@import "theme.css";`, eligible: true},
		{name: "URL text in string", stylesheet: `a::after { content: "url" }`, eligible: true},
		{name: "escaped external URL", stylesheet: `body { background: u\72l(https://example.invalid/cover.png) }`},
		{name: "escaped external import", stylesheet: `@im\70ort "https://example.invalid/theme.css";`},
		{name: "missing package asset", stylesheet: `body { background: url(../Images/missing.png) }`},
		{name: "protocol-relative URL", stylesheet: `body { background: url("//host.invalid/x") }`},
		// A leading space hid the "//" and then became part of a directory
		// name, so with an entry crafted to carry that name the reference named
		// an archive entry here and a host to a renderer.
		{name: "protocol-relative URL behind a space",
			stylesheet: `body { background: url(" //host.invalid/x") }`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := zipBytes(t, validEPUBEntries(
				zipEntry{name: "OPS/content.opf", body: `<package><manifest><item id="css" href="Styles/book.css"/><item id="cover" href="Images/cover.png"/></manifest><spine/></package>`},
				zipEntry{name: "OPS/Styles/book.css", body: tt.stylesheet},
				zipEntry{name: "OPS/Styles/theme.css", body: `body { color: black }`},
				zipEntry{name: "OPS/Images/cover.png", body: "synthetic image"},
				// The entry the crafted reference resolves to when the space is
				// measured rather than discarded.
				zipEntry{name: "OPS/Styles/ /host.invalid/x", body: "decoy"},
			))
			record := mustInspect(t, bytes.NewReader(data),
				inspectionPolicy(data, "book.epub", "application/epub+zip"))
			assert.Equal(t, tt.eligible, record.Eligible)
			if !tt.eligible {
				assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
			}
		})
	}
}

func TestInspectCountsODSRepeatedCells(t *testing.T) {
	t.Parallel()
	data := zipBytes(t, []zipEntry{
		{name: "mimetype", body: "application/vnd.oasis.opendocument.spreadsheet"},
		{name: "META-INF/manifest.xml", body: `<manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0"/>`},
		{name: "content.xml", body: `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0"><office:body><office:spreadsheet><table:table><table:table-column table:number-columns-repeated="3"/><table:table-row table:number-rows-repeated="500"><table:table-cell table:number-columns-repeated="200"/></table:table-row></table:table></office:spreadsheet></office:body></office:document-content>`},
	})
	policy := inspectionPolicy(data, "book.ods", "application/vnd.oasis.opendocument.spreadsheet")
	policy.MaxCells = 100_000
	record := mustInspect(t, bytes.NewReader(data), policy)
	require.True(t, record.Eligible, record.Reason)
	assert.Equal(t, int64(100_000), record.Measurements.Cells)

	policy.MaxCells--
	record = mustInspect(t, bytes.NewReader(data), policy)
	assert.False(t, record.Eligible)
	assert.Equal(t, media.CapabilityReasonSemanticUnits, record.Reason)
}

// An XML attribute name is case-sensitive and belongs to a namespace, so one
// that differs in either states nothing about the repeat. Matching the local
// name alone let a foreign attribute stand in for the real one and hide the
// cells it stands for from the limit.
func TestInspectCountsODSRepeatsByTheTableAttribute(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, attributes string
		cells            int64
	}{
		{name: "table attribute", attributes: `table:number-rows-repeated="20000"`, cells: 4_000_000},
		{name: "unqualified attribute", attributes: `number-rows-repeated="20000"`, cells: 4_000_000},
		// A foreign attribute placed first used to be read instead of the real
		// one, which is the whole of the bypass.
		{name: "foreign attribute first",
			attributes: `x:number-rows-repeated="1" table:number-rows-repeated="20000"`,
			cells:      4_000_000},
		{name: "foreign attribute alone", attributes: `x:number-rows-repeated="20000"`, cells: 200},
		{name: "wrong case", attributes: `table:NUMBER-ROWS-REPEATED="20000"`, cells: 200},
		// The document is invalid and a consumer need not agree which repeat it
		// takes, so the largest is counted rather than whichever came last.
		{name: "repeated attribute, smaller last",
			attributes: `table:number-rows-repeated="20000" table:number-rows-repeated="1"`,
			cells:      4_000_000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			content := `<office:document-content ` +
				`xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" ` +
				`xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0" ` +
				`xmlns:x="http://example.test/x"><office:body><office:spreadsheet>` +
				`<table:table><table:table-row ` + tt.attributes + `>` +
				`<table:table-cell table:number-columns-repeated="200"/>` +
				`</table:table-row></table:table></office:spreadsheet></office:body>` +
				`</office:document-content>`
			data := zipBytes(t, []zipEntry{
				{name: "mimetype", body: "application/vnd.oasis.opendocument.spreadsheet"},
				{name: "META-INF/manifest.xml", body: `<manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0"/>`},
				{name: "content.xml", body: content},
			})
			policy := inspectionPolicy(data, "book.ods",
				"application/vnd.oasis.opendocument.spreadsheet")
			policy.MaxCells = 1_000_000
			record := mustInspect(t, bytes.NewReader(data), policy)
			assert.Equal(t, tt.cells, record.Measurements.Cells)
			assert.Equal(t, tt.cells <= policy.MaxCells, record.Eligible, record.Reason)
		})
	}
}

func TestInspectUsesEPUBContainerPackagePath(t *testing.T) {
	t.Parallel()
	data := zipBytes(t, []zipEntry{
		{name: "mimetype", body: "application/epub+zip"},
		{name: "META-INF/container.xml", body: `<container xmlns="urn:oasis:names:tc:opendocument:xmlns:container" version="1.0"><rootfiles><rootfile full-path="OPS/package.bin" media-type="application/oebps-package+xml"/></rootfiles></container>`},
		{name: "OPS/package.bin", body: `<package><manifest><item id="a" href="a.xhtml"/><item id="b" href="b.xhtml"/></manifest><spine><itemref idref="a"/><itemref idref="b"/></spine></package>`},
	})
	policy := inspectionPolicy(data, "book.epub", "application/epub+zip")
	policy.MaxResources = 1
	policy.MaxSpineItems = 1
	record := mustInspect(t, bytes.NewReader(data), policy)
	assert.False(t, record.Eligible)
	assert.Equal(t, media.CapabilityReasonSemanticUnits, record.Reason)
	assert.Equal(t, int64(2), record.Measurements.Resources)
	assert.Equal(t, int64(2), record.Measurements.SpineItems)
}

// Unlike xml:base, an HTML <base> sets the base URI of the whole document, so a
// renderer resolves every reference against it. Containment measured from the
// entry's own directory let a climbing base buy distance for every reference
// after it.
func TestInspectMeasuresContainmentFromTheDocumentBase(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, base, reference string
		eligible              bool
	}{
		{name: "base climbs and reference spends it", base: "../../", reference: "../secret"},
		{name: "base climbs and reference spends more", base: "../../", reference: "../../secret"},
		// The base moves where the document resolves from, not how far a
		// reference may go once it is there.
		{name: "base climbs and reference stays inside", base: "../../",
			reference: "cover.png", eligible: true},
		{name: "base climbs one level", base: "../", reference: "cover.png", eligible: true},
		// A base descends, so a reference has further to climb before it leaves.
		{name: "base descends", base: "assets/", reference: "../../../secret", eligible: true},
		// The base is a locator itself, and resolves from where the document
		// sits rather than from its own answer.
		{name: "base leaves the container", base: "../../../../",
			reference: "cover.png"},
		{name: "remote base", base: "https://example.invalid/", reference: "cover.png"},
		// A consumer discards the whitespace before resolving, so a base
		// spelled with it climbs just as far as one spelled without.
		{name: "base wrapped in spaces", base: " ../../ ", reference: "../secret"},
		{name: "base split by a tab", base: "..\t/../", reference: "../secret"},
		{name: "base wrapped in spaces stays inside", base: " ../../ ",
			reference: "cover.png", eligible: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			data := zipBytes(t, validEPUBEntries(
				zipEntry{name: "OPS/content.opf", body: `<package><manifest>` +
					`<item id="c" href="text/c.xhtml" media-type="application/xhtml+xml"/>` +
					`</manifest><spine><itemref idref="c"/></spine></package>`},
				zipEntry{name: "OPS/text/c.xhtml", body: `<html xmlns="http://www.w3.org/1999/xhtml">` +
					`<head><base href="` + tt.base + `"/></head>` +
					`<body><img src="` + tt.reference + `"/></body></html>`},
			))
			record := mustInspect(t, bytes.NewReader(data),
				inspectionPolicy(data, "book.epub", "application/epub+zip"))
			assert.Equal(t, tt.eligible, record.Eligible, record.Reason)
		})
	}

	// An element name is case-sensitive to an XML parser and not to an HTML one,
	// so a document spelling it <BASE> is read both ways by the readers that
	// exist. Honouring it may only remove room from a later reference, never add
	// it, because the parser that ignores the element resolves from where the
	// document sits.
	spellings := []struct {
		name, element, base, reference string
		eligible                       bool
	}{
		{name: "mixed case base may not grant room", element: "BASE",
			base: "images/", reference: "../../../secret"},
		{name: "mixed case base still removes room", element: "BASE",
			base: "../../", reference: "../secret"},
		{name: "exact base grants room", element: "base",
			base: "images/", reference: "../../../secret", eligible: true},
	}
	for _, tt := range spellings {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			data := zipBytes(t, validEPUBEntries(
				zipEntry{name: "OPS/content.opf", body: `<package><manifest>` +
					`<item id="c" href="text/c.xhtml" media-type="application/xhtml+xml"/>` +
					`</manifest><spine><itemref idref="c"/></spine></package>`},
				zipEntry{name: "OPS/text/c.xhtml", body: `<html xmlns="http://www.w3.org/1999/xhtml">` +
					`<head><` + tt.element + ` href="` + tt.base + `"/></head>` +
					`<body><img src="` + tt.reference + `"/></body></html>`},
			))
			record := mustInspect(t, bytes.NewReader(data),
				inspectionPolicy(data, "book.epub", "application/epub+zip"))
			assert.Equal(t, tt.eligible, record.Eligible, record.Reason)
		})
	}

	// The base's own href resolves from where the document sits. That exemption
	// covers the href alone: markup nested inside the element resolves from the
	// base like the rest of the document.
	t.Run("reference nested inside the base", func(t *testing.T) {
		t.Parallel()
		data := zipBytes(t, validEPUBEntries(
			zipEntry{name: "OPS/content.opf", body: `<package><manifest>` +
				`<item id="c" href="text/c.xhtml" media-type="application/xhtml+xml"/>` +
				`</manifest><spine><itemref idref="c"/></spine></package>`},
			zipEntry{name: "OPS/text/c.xhtml", body: `<html xmlns="http://www.w3.org/1999/xhtml">` +
				`<head><base href="../../"><img src="../secret"/></base></head>` +
				`<body/></html>`},
		))
		record := mustInspect(t, bytes.NewReader(data),
			inspectionPolicy(data, "book.epub", "application/epub+zip"))
		assert.False(t, record.Eligible)
		assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
	})

	// Only the unqualified href states the document base. A renderer ignores a
	// namespaced one, so honouring it would move the origin somewhere the
	// renderer never resolves from, and a base that descends there would leave
	// a reference measured with more room than it has.
	t.Run("namespaced href does not state the base", func(t *testing.T) {
		t.Parallel()
		data := zipBytes(t, validEPUBEntries(
			zipEntry{name: "OPS/content.opf", body: `<package><manifest>` +
				`<item id="c" href="text/c.xhtml" media-type="application/xhtml+xml"/>` +
				`</manifest><spine><itemref idref="c"/></spine></package>`},
			zipEntry{name: "OPS/text/c.xhtml", body: `<html xmlns="http://www.w3.org/1999/xhtml">` +
				`<head><base xmlns:x="http://example.test/x" x:href="assets/"/></head>` +
				`<body><img src="../../../secret"/></body></html>`},
		))
		record := mustInspect(t, bytes.NewReader(data),
			inspectionPolicy(data, "book.epub", "application/epub+zip"))
		assert.False(t, record.Eligible)
		assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
	})

	// A <base> applies to the whole document, including references written
	// before it, so reading it only when it is reached would leave those
	// measured against the directory the renderer no longer uses.
	t.Run("reference before the base", func(t *testing.T) {
		t.Parallel()
		data := zipBytes(t, validEPUBEntries(
			zipEntry{name: "OPS/content.opf", body: `<package><manifest>` +
				`<item id="c" href="text/c.xhtml" media-type="application/xhtml+xml"/>` +
				`</manifest><spine><itemref idref="c"/></spine></package>`},
			zipEntry{name: "OPS/text/c.xhtml", body: `<html xmlns="http://www.w3.org/1999/xhtml">` +
				`<head><link href="../secret"/><base href="../../"/></head>` +
				`<body/></html>`},
		))
		record := mustInspect(t, bytes.NewReader(data),
			inspectionPolicy(data, "book.epub", "application/epub+zip"))
		assert.False(t, record.Eligible)
		assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
	})
}

// A standalone document has no container, so a rooted path names no part of one
// and pins a location on the host instead, the way "C:\secret.txt" does. Inside
// a container the same spelling names the container root and stays local.
func TestInspectClassifiesRootedPathsByContainer(t *testing.T) {
	t.Parallel()
	standalone := []struct {
		reference string
		eligible  bool
	}{
		{reference: "/etc/passwd"},
		{reference: "/images/logo.png"},
		{reference: `\\host\share`},
		// A relative reference lands wherever the consumer put the document,
		// so it pins nothing and names no place.
		{reference: "cover.png", eligible: true},
		{reference: "assets/cover.png", eligible: true},
	}
	for _, tt := range standalone {
		t.Run("standalone "+tt.reference, func(t *testing.T) {
			t.Parallel()
			data := []byte(`<doc><image href="` + tt.reference + `"/></doc>`)
			record := mustInspect(t, bytes.NewReader(data),
				inspectionPolicy(data, "doc.xml", "application/xml"))
			assert.Equal(t, tt.eligible, record.Eligible, record.Reason)
		})
	}

	// The container root is how a legitimate OPC part name is spelled, so the
	// same reference stays local when there is a container to name.
	t.Run("rooted part name inside a container", func(t *testing.T) {
		t.Parallel()
		data := zipBytes(t, validXLSXEntries(zipEntry{name: "xl/worksheets/sheet1.xml",
			body: `<worksheet><drawing r:href="/xl/styles.xml"/></worksheet>`}))
		record := mustInspect(t, bytes.NewReader(data),
			inspectionPolicy(data, "book.xlsx",
				"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"))
		assert.True(t, record.Eligible, record.Reason)
	})
}

func TestInspectCountsFinitePresentationSpreadsheetAndEPUBUnits(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		filename   string
		mediaType  string
		entries    []zipEntry
		family     string
		assertions func(*testing.T, media.CapabilityRecord)
	}{
		{
			name: "slides", filename: "deck.pptx", mediaType: "application/vnd.openxmlformats-officedocument.presentationml.presentation",
			entries: validPPTXEntries(
				zipEntry{name: "ppt/slides/slide1.xml", body: "<slide/>"},
				zipEntry{name: "ppt/slides/slide2.xml", body: "<slide/>"},
			), family: "presentation",
			assertions: func(t *testing.T, r media.CapabilityRecord) {
				t.Helper()
				assert.Equal(t, int64(2), r.Measurements.Slides)
			},
		},
		{
			name: "sheets and cells", filename: "book.xlsx", mediaType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
			entries: validXLSXEntries(zipEntry{name: "xl/worksheets/sheet1.xml", body: `<worksheet><c/><c/></worksheet>`}), family: "spreadsheet",
			assertions: func(t *testing.T, r media.CapabilityRecord) {
				t.Helper()
				assert.Equal(t, int64(1), r.Measurements.Sheets)
				assert.Equal(t, int64(2), r.Measurements.Cells)
			},
		},
		{
			name: "spine and resources", filename: "book.epub", mediaType: "application/epub+zip",
			entries: validEPUBEntries(zipEntry{name: "OPS/content.opf", body: `<package><manifest><item id="a" href="a.xhtml"/><item id="b" href="b.png"/></manifest><spine><itemref idref="a"/></spine></package>`}), family: "ebook",
			assertions: func(t *testing.T, r media.CapabilityRecord) {
				t.Helper()
				assert.Equal(t, int64(1), r.Measurements.SpineItems)
				assert.Equal(t, int64(2), r.Measurements.Resources)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			data := zipBytes(t, tt.entries)
			record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, tt.filename, tt.mediaType))
			require.True(t, record.Eligible, record.Reason)
			assert.Equal(t, tt.family, record.MediaFamily)
			tt.assertions(t, record)
		})
	}
}

func TestInspectRejectsDeceptiveDeclaredFormatAndFilename(t *testing.T) {
	t.Parallel()
	pdf := syntheticPDF("deceptive")
	tests := []struct {
		name, filename, mediaType string
		data                      []byte
	}{
		{name: "PDF with text filename", filename: "report.txt", mediaType: "application/pdf", data: pdf},
		{name: "text declared as PDF", filename: "report.pdf", mediaType: "application/pdf", data: []byte("not a PDF")},
		{name: "OOXML declared generic ZIP", filename: "deck.pptx", mediaType: "application/zip", data: zipBytes(t, validPPTXEntries())},
		{name: "PPTX without main markers", filename: "deck.pptx", mediaType: "application/vnd.openxmlformats-officedocument.presentationml.presentation", data: zipBytes(t, []zipEntry{{name: "ppt/slides/slide1.xml", body: "<slide/>"}})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			record := mustInspect(t, bytes.NewReader(tt.data), inspectionPolicy(tt.data, tt.filename, tt.mediaType))
			assert.False(t, record.Eligible)
			assert.Equal(t, media.CapabilityReasonMalformed, record.Reason)
		})
	}
}

func TestInspectBindsVisualAndStandaloneXMLIdentity(t *testing.T) {
	t.Parallel()
	png := mediatest.PNG(4, 3, nil)
	for _, filename := range []string{"image.txt", "image.jpeg"} {
		policy := inspectionPolicy(png, filename, "image/png")
		policy.MaxPixels, policy.MaxFrames = 100, 2
		record := mustInspect(t, bytes.NewReader(png), policy)
		assert.False(t, record.Eligible)
		assert.Equal(t, media.CapabilityReasonMalformed, record.Reason)
	}
	policy := inspectionPolicy(png, "image.png", "image/png")
	policy.MaxPixels, policy.MaxFrames = 100, 2
	record := mustInspect(t, bytes.NewReader(png), policy)
	assert.True(t, record.Eligible)

	xml := []byte(`<!DOCTYPE root SYSTEM "file:///tmp/private.dtd"><root/>`)
	record = mustInspect(t, bytes.NewReader(xml), inspectionPolicy(xml, "record.xml", "application/xml"))
	assert.False(t, record.Eligible)
	assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
}

func TestInspectRejectsUnregisteredFamily(t *testing.T) {
	t.Parallel()
	data := []byte("legacy binary document")
	record := mustInspect(t, bytes.NewReader(data), inspectionPolicy(data, "report.doc", "application/msword"))
	assert.False(t, record.Eligible)
	assert.Equal(t, media.CapabilityReasonUnboundedFamily, record.Reason)
}

func TestInspectBoundsPDFPagesAndWAVDuration(t *testing.T) {
	t.Parallel()
	pdf := syntheticPDFPages(2, "bounds")
	pdfPolicy := inspectionPolicy(pdf, "report.pdf", "application/pdf")
	pdfPolicy.MaxPages = 1
	record := mustInspect(t, bytes.NewReader(pdf), pdfPolicy)
	assert.Equal(t, int64(2), record.Measurements.Pages)
	assert.Equal(t, media.CapabilityReasonSemanticUnits, record.Reason)

	wav := wavBytes(8_000, 8_000)
	wavPolicy := inspectionPolicy(wav, "sample.wav", "audio/wav")
	wavPolicy.MaxDurationMS = 500
	record = mustInspect(t, bytes.NewReader(wav), wavPolicy)
	assert.Equal(t, int64(1_000), record.Measurements.DurationMS)
	assert.Equal(t, media.CapabilityReasonVisualBounds, record.Reason)
}

func TestInspectResolvesAndBoundsAuthoritativePDFObjects(t *testing.T) {
	t.Parallel()
	t.Run("xref ignores unreferenced duplicate", func(t *testing.T) {
		pdf := syntheticPDFObjects("xref-authority", []string{
			"<< /Type /Catalog /Pages 2 0 R >>",
			"<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>",
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
		}, "2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")
		policy := inspectionPolicy(pdf, "report.pdf", "application/pdf")
		policy.MaxPages = 1
		record := mustInspect(t, bytes.NewReader(pdf), policy)
		assert.Equal(t, int64(2), record.Measurements.Pages)
		assert.Equal(t, media.CapabilityReasonSemanticUnits, record.Reason)
	})

	buildStreamPDF := func(t *testing.T, decoded []byte) []byte {
		t.Helper()
		var compressed bytes.Buffer
		writer := zlib.NewWriter(&compressed)
		_, err := writer.Write(decoded)
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		return syntheticPDFObjects("indirect-stream", []string{
			"<< /Type /Catalog /Pages 2 0 R >>",
			"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R >>",
			fmt.Sprintf("<< /Length 5 0 R /Filter /FlateDecode >>\nstream\n%s\nendstream", compressed.Bytes()),
			strconv.Itoa(compressed.Len()),
		})
	}

	t.Run("indirect stream length", func(t *testing.T) {
		decoded := []byte("BT /F1 12 Tf 72 720 Td (bounded) Tj ET")
		pdf := buildStreamPDF(t, decoded)
		record := mustInspect(t, bytes.NewReader(pdf),
			inspectionPolicy(pdf, "report.pdf", "application/pdf"))
		require.True(t, record.Eligible, record.Reason)
		assert.Equal(t, int64(len(decoded)), record.Measurements.ExpandedBytes)
	})

	t.Run("aggregate expansion", func(t *testing.T) {
		pdf := buildStreamPDF(t, bytes.Repeat([]byte("expanded "), 100_000))
		policy := inspectionPolicy(pdf, "report.pdf", "application/pdf")
		policy.MaxExpandedBytes = 128
		record := mustInspect(t, bytes.NewReader(pdf), policy)
		assert.False(t, record.Eligible)
		assert.Equal(t, media.CapabilityReasonExpandedBytes, record.Reason)
	})

	for _, testCase := range []struct {
		name, action string
	}{
		{name: "URI action", action: `/OpenAction << /S /URI /URI (https://example.invalid/probe) >>`},
		{name: "remote go-to action", action: `/OpenAction << /S /GoToR /F (remote.pdf) /D [0 /Fit] >>`},
		{name: "launch action", action: `/OpenAction << /S /Launch /F (program.exe) >>`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			pdf := syntheticPDFObjects("external-action", []string{
				fmt.Sprintf("<< /Type /Catalog /Pages 2 0 R %s >>", testCase.action),
				"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
				"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
			})
			record := mustInspect(t, bytes.NewReader(pdf),
				inspectionPolicy(pdf, "report.pdf", "application/pdf"))
			assert.False(t, record.Eligible)
			assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
		})
	}

	// /Type is optional in a file specification, so a path entry decides, in
	// whichever of the five path keys carries it. An embedded file travels
	// inside the document and reaches nothing outside.
	fileSpecifications := []struct {
		name, object string
		eligible     bool
	}{
		{name: "typed", object: "<< /Type /Filespec /F (remote.txt) /AFRelationship /Data >>"},
		{name: "typeless", object: "<< /F (remote.txt) /AFRelationship /Data >>"},
		{name: "unicode path", object: "<< /UF (remote.txt) >>"},
		{name: "hex path", object: "<< /F <72656d6f74652e747874> >>"},
		{name: "dos path", object: `<< /Type /Filespec /DOS (C:\\share\\remote.txt) >>`},
		{name: "mac path", object: "<< /Type /Filespec /Mac (Disk:remote.txt) >>"},
		{name: "unix path", object: "<< /Type /Filespec /Unix (/etc/passwd) >>"},
		{name: "embedded", object: "<< /Type /Filespec /F (data.txt) /EF << /F 5 0 R >> >>", eligible: true},
		// An /EF that names no stream leaves a viewer nothing to open, and a
		// viewer with nothing to open falls back to the path. Reading the key's
		// presence alone let it stand in for a file that never travelled.
		{name: "empty embedded file", object: "<< /Type /Filespec /F (/etc/passwd) /EF << >> >>"},
		{name: "embedded names a non-stream",
			object: "<< /Type /Filespec /F (/etc/passwd) /EF << /F 6 0 R >> >>"},
		{name: "embedded names an integer",
			object: "<< /Type /Filespec /F (/etc/passwd) /EF << /F 42 >> >>"},
		{name: "embedded under a key that holds no path",
			object: "<< /Type /Filespec /F (/etc/passwd) /EF << /Junk 5 0 R >> >>"},
		// ISO 32000-1 §7.11.4 has /EF carry a subset of the path keys, and an
		// ordinary attachment is a /F and a /UF name over one stream. The file
		// is embedded, so requiring a stream per path key would reject it.
		{name: "one stream covers the specification", eligible: true,
			object: "<< /Type /Filespec /F (data.txt) /UF (data.txt) /EF << /F 5 0 R >> >>"},
	}
	for _, testCase := range fileSpecifications {
		t.Run("file specification "+testCase.name, func(t *testing.T) {
			pdf := syntheticPDFObjects("file-spec", []string{
				"<< /Type /Catalog /Pages 2 0 R /AF [4 0 R] >>",
				"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
				"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
				testCase.object,
				"<< /Type /EmbeddedFile /Length 4 >>\nstream\ndata\nendstream",
				"<< /Type /NotAStream /Value 1 >>",
			})
			record := mustInspect(t, bytes.NewReader(pdf),
				inspectionPolicy(pdf, "report.pdf", "application/pdf"))
			assert.Equal(t, testCase.eligible, record.Eligible, record.Reason)
			if !testCase.eligible {
				assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
			}
		})
	}

	// An annotation's /F is an integer flags field, not a path.
	t.Run("annotation flags", func(t *testing.T) {
		pdf := syntheticPDFObjects("annot-flags", []string{
			"<< /Type /Catalog /Pages 2 0 R >>",
			"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
			"<< /Type /Annot /Subtype /Text /Rect [0 0 1 1] /F 4 >>",
		})
		record := mustInspect(t, bytes.NewReader(pdf),
			inspectionPolicy(pdf, "report.pdf", "application/pdf"))
		assert.True(t, record.Eligible, record.Reason)
	})

	// Clickable page Link annotations with plain /S /URI actions (and a catalog
	// /URI base dictionary) are passive hyperlink metadata rather than remote
	// resources fetched during conversion. Automatic triggers (/OpenAction, /AA),
	// non-Link annotations, action smuggling, and external file specifications
	// must still be rejected as external_reference.
	t.Run("clickable hyperlinks and URI boundaries", func(t *testing.T) {
		cases := []struct {
			name     string
			objects  []string
			eligible bool
		}{
			{
				name:     "inline link annotation URI action",
				eligible: true,
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [<< /Type /Annot /Subtype /Link /Rect [72 700 200 720] /A << /Type /Action /S /URI /URI (https://example.com/receipt) >> >>] >>",
				},
			},
			{
				name:     "indirect link annotation and URI action with flags and page back-ref",
				eligible: true,
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [72 700 200 720] /F 4 /P 3 0 R /A 5 0 R >>",
					"<< /Type /Action /S /URI /URI (https://example.com/invoice) /IsMap false >>",
				},
			},
			{
				name:     "minimal link omitting optional Type with hex URI and mailto",
				eligible: true,
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R 5 0 R] >>",
					"<< /Subtype /Link /Rect [0 0 100 20] /A << /S /URI /URI <68747470733a2f2f6578616d706c652e636f6d> >> >>",
					"<< /Subtype /Link /Rect [0 30 100 50] /A << /S /URI /URI 6 0 R >> >>",
					"(mailto:billing@example.com)",
				},
			},
			{
				name:     "indirect Annots array across nested Pages tree",
				eligible: true,
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Pages /Parent 2 0 R /Kids [4 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 3 0 R /MediaBox [0 0 612 792] /Annots 5 0 R >>",
					"[6 0 R << /Subtype /Link /Rect [0 30 100 50] /A << /S /URI /URI (https://example.com/inline) >> >>]",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /A 7 0 R >>",
					"<< /S /URI /URI (https://example.com/indirect) >>",
				},
			},
			{
				name:     "tagged PDF link referenced from both Page Annots and StructTreeRoot OBJR",
				eligible: true,
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R /MarkInfo << /Marked true >> /StructTreeRoot 6 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /A 5 0 R >>",
					"<< /Type /Action /S /URI /URI (https://example.com/tagged) >>",
					"<< /Type /StructTreeRoot /K [7 0 R] >>",
					"<< /Type /StructElem /S /Link /P 6 0 R /K << /Type /OBJR /Pg 3 0 R /Obj 4 0 R >> >>",
				},
			},
			{
				name:     "multiple link annotations sharing one indirect URI action",
				eligible: true,
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R 5 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /A 6 0 R >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 30 100 50] /A 6 0 R >>",
					"<< /S /URI /URI (https://example.com/shared) >>",
				},
			},
			{
				name:     "catalog URI base dictionary with relative link",
				eligible: true,
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R /URI << /Base (https://example.com/) >> >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /A << /S /URI /URI (receipts/42) >> >>",
				},
			},
			{
				name:     "indirect catalog URI base dictionary",
				eligible: true,
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R /URI 4 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
					"<< /Base (https://example.com/) >>",
				},
			},
			{
				name:     "link URI action with safe internal GoTo Next",
				eligible: true,
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /A << /S /URI /URI (https://example.com) /Next << /S /GoTo /D [3 0 R /Fit] >> >> >>",
				},
			},
			{
				name: "shared indirect URI action also used in OpenAction",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R /OpenAction 5 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /A 5 0 R >>",
					"<< /S /URI /URI (https://example.invalid/ssrf) >>",
				},
			},
			{
				name: "page AA open URI action",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /AA << /O << /S /URI /URI (https://example.invalid/page-open) >> >> >>",
				},
			},
			{
				name: "catalog AA close URI action",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R /AA << /WC << /S /URI /URI (https://example.invalid/close) >> >> >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
				},
			},
			{
				name: "link annotation AA hover URI action",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /AA << /E << /S /URI /URI (https://example.invalid/hover) >> >> >>",
				},
			},
			{
				name: "widget annotation URI action",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Widget /Rect [0 0 100 20] /A << /S /URI /URI (https://example.invalid/widget) >> >>",
				},
			},
			{
				name: "link-shaped dict outside Page Annots",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R /Extra << /Type /Annot /Subtype /Link /Rect [0 0 100 20] /A << /S /URI /URI (https://example.invalid/fake) >> >> >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
				},
			},
			{
				name: "link annotation GoToR action",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /A << /S /GoToR /F (remote.pdf) /D [0 /Fit] >> >>",
				},
			},
			{
				name: "link annotation Launch action",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /A << /S /Launch /F (program.exe) >> >>",
				},
			},
			{
				name: "link annotation SubmitForm URL action",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /A << /S /SubmitForm /F << /FS /URL /F (https://example.invalid/submit) >> >> >>",
				},
			},
			{
				name: "link URI action smuggling file spec path",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /A << /S /URI /URI (https://example.com) /F (/etc/passwd) >> >>",
				},
			},
			{
				name: "link URI action smuggling FS URL",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /A << /S /URI /URI (https://example.com) /FS /URL >> >>",
				},
			},
			{
				name: "link URI action chaining Launch via Next",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /A << /S /URI /URI (https://example.com) /Next << /S /Launch /F (program.exe) >> >> >>",
				},
			},
			{
				name: "link URI action chaining URI via Next",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /A << /S /URI /URI (https://example.com) /Next << /S /URI /URI (https://example.invalid/second) >> >> >>",
				},
			},
			{
				name: "link action missing /S /URI",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /A << /URI (https://example.invalid) >> >>",
				},
			},
			{
				name: "link action pointing to stream dict",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /A 5 0 R >>",
					"<< /S /URI /URI (https://example.invalid) /Length 4 >>\nstream\ndata\nendstream",
				},
			},
			{
				name: "catalog URI dict smuggling file spec path",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R /URI << /Base (https://example.com/) /F (/etc/passwd) >> >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
				},
			},
			{
				name: "catalog URI holding action dict instead of Base dict",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R /URI << /S /URI /URI (https://example.invalid) >> >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
				},
			},
			{
				name: "URI entry placed directly on Link annotation instead of /A",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /S /URI /URI (https://example.invalid) >>",
				},
			},
			{
				name: "link annotation with polyglot /S entry",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] >>",
					"<< /Type /Annot /Subtype /Link /Rect [0 0 100 20] /S /GoTo /A << /S /URI /URI (https://example.invalid) >> >>",
				},
			},
			{
				name: "URI Base dictionary on non-catalog object",
				objects: []string{
					"<< /Type /Catalog /Pages 2 0 R /Extra << /URI << /Base (https://example.com/) >> >> >>",
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pdf := syntheticPDFObjects("pdf-links", tc.objects)
				record := mustInspect(t, bytes.NewReader(pdf),
					inspectionPolicy(pdf, "report.pdf", "application/pdf"))
				assert.Equal(t, tc.eligible, record.Eligible, record.Reason)
				if tc.eligible {
					assert.Equal(t, media.CapabilityReasonEligible, record.Reason)
					pages, countErr := media.CountPDFPages(t.Context(), pdf)
					require.NoError(t, countErr)
					assert.Equal(t, int64(1), pages)
				} else {
					assert.Equal(t, media.CapabilityReasonExternalReference, record.Reason)
					_, countErr := media.CountPDFPages(t.Context(), pdf)
					require.Error(t, countErr)
				}
			})
		}
	})

	t.Run("xref and object streams", func(t *testing.T) {
		bodies := []string{
			"<< /Type /Catalog /Pages 2 0 R >>",
			"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
		}
		second := len(bodies[0]) + 1
		third := second + len(bodies[1]) + 1
		prolog := fmt.Sprintf("1 0 2 %d 3 %d ", second, third)
		decoded := []byte(prolog + strings.Join(bodies, " "))
		var compressed bytes.Buffer
		writer := zlib.NewWriter(&compressed)
		_, err := writer.Write(decoded)
		require.NoError(t, err)
		require.NoError(t, writer.Close())

		var pdf bytes.Buffer
		_, _ = pdf.WriteString("%PDF-1.5\n")
		objectStreamOffset := pdf.Len()
		_, _ = fmt.Fprintf(&pdf, "4 0 obj\n<< /Type /ObjStm /N 3 /First %d /Length %d /Filter /FlateDecode >>\nstream\n", len(prolog), compressed.Len())
		_, _ = pdf.Write(compressed.Bytes())
		_, _ = pdf.WriteString("\nendstream\nendobj\n")
		xrefOffset := pdf.Len()
		entries := make([]byte, 0, 6*7)
		appendEntry := func(kind byte, field1 uint32, field2 uint16) {
			entries = append(entries, kind, byte(field1>>24), byte(field1>>16), byte(field1>>8), byte(field1), byte(field2>>8), byte(field2))
		}
		appendEntry(0, 0, math.MaxUint16)
		appendEntry(2, 4, 0)
		appendEntry(2, 4, 1)
		appendEntry(2, 4, 2)
		appendEntry(1, uint32(objectStreamOffset), 0) // #nosec G115 -- synthetic fixture is bounded
		appendEntry(1, uint32(xrefOffset), 0)         // #nosec G115 -- synthetic fixture is bounded
		_, _ = fmt.Fprintf(&pdf, "5 0 obj\n<< /Type /XRef /Size 6 /Root 1 0 R /W [1 4 2] /Length %d >>\nstream\n", len(entries))
		_, _ = pdf.Write(entries)
		_, _ = fmt.Fprintf(&pdf, "\nendstream\nendobj\nstartxref\n%d\n%%%%EOF\n", xrefOffset)

		data := pdf.Bytes()
		record := mustInspect(t, bytes.NewReader(data),
			inspectionPolicy(data, "report.pdf", "application/pdf"))
		require.True(t, record.Eligible, record.Reason)
		assert.Equal(t, int64(1), record.Measurements.Pages)
		assert.Positive(t, record.Measurements.ExpandedBytes)
	})
}

func TestInspectRejectsForgedWAVRateAndTrailingBytes(t *testing.T) {
	t.Parallel()
	tests := map[string]func([]byte) []byte{
		"forged byte rate": func(data []byte) []byte {
			binary.LittleEndian.PutUint32(data[28:32], 1<<30)
			return data
		},
		"trailing bytes outside RIFF": func(data []byte) []byte {
			return append(data, []byte("trailing")...)
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wav := mutate(wavBytes(8_000, 8_000))
			policy := inspectionPolicy(wav, "sample.wav", "audio/wav")
			policy.MaxDurationMS = 2_000
			record := mustInspect(t, bytes.NewReader(wav), policy)
			assert.False(t, record.Eligible)
			assert.Equal(t, media.CapabilityReasonMalformed, record.Reason)
		})
	}
}

func TestInspectRejectsPathLikePortableFilename(t *testing.T) {
	t.Parallel()
	data := []byte("alpha\n")
	for _, filename := range []string{".", "..", `folder\notes.txt`, "folder/notes.txt"} {
		policy := inspectionPolicy(data, filename, "text/plain")
		_, err := media.InspectCapability(t.Context(), bytes.NewReader(data), policy)
		require.ErrorContains(t, err, "filename", filename)
	}
}

func TestInspectCountsOnlyPDFPageTreeObjects(t *testing.T) {
	t.Parallel()
	pdf := syntheticPDF("/Type /Page in a comment")
	policy := inspectionPolicy(pdf, "report.pdf", "application/pdf")
	policy.MaxPages = 1
	record := mustInspect(t, bytes.NewReader(pdf), policy)
	require.True(t, record.Eligible, record.Reason)
	assert.Equal(t, int64(1), record.Measurements.Pages)
}

func TestInspectRejectsExcessivelyDeepPDFPageTree(t *testing.T) {
	t.Parallel()
	pdf := syntheticDeepPDF(300)
	policy := inspectionPolicy(pdf, "report.pdf", "application/pdf")
	policy.MaxPages = 1
	record := mustInspect(t, bytes.NewReader(pdf), policy)
	assert.False(t, record.Eligible)
	assert.Equal(t, media.CapabilityReasonMalformed, record.Reason)
}

func TestInspectBoundsVideoFramesFromValidatedSampleTables(t *testing.T) {
	t.Parallel()
	video := mediatest.H265MP4()
	decoy := make([]byte, 20)
	binary.BigEndian.PutUint32(decoy[:4], 20)
	copy(decoy[4:8], "stsz")
	binary.BigEndian.PutUint32(decoy[16:20], 100)
	video = append(video, mediatest.Box("free", decoy)...)
	policy := inspectionPolicy(video, "clip.mp4", "video/mp4")
	policy.MaxPixels = 16 * 16
	policy.MaxFrames = 1
	policy.MaxDurationMS = 1_000
	record := mustInspect(t, bytes.NewReader(video), policy)
	require.True(t, record.Eligible, record.Reason)
	assert.Equal(t, int64(1), record.Measurements.Frames)

	policy.MaxFrames = 0
	record = mustInspect(t, bytes.NewReader(video), policy)
	assert.False(t, record.Eligible)
	assert.Equal(t, media.CapabilityReasonVisualBounds, record.Reason)
}

// TestInspectCapabilityRejectsMalformedVideoStructure catches capability gates
// that accept broken MP4 sample tables, missing media payloads, out-of-bounds
// or overlapping chunk assignments, or unreferenced sample-to-chunk runs.
func TestInspectCapabilityRejectsMalformedVideoStructure(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		build func(t *testing.T) []byte
	}{
		{
			name: "missing sample-to-chunk authority",
			build: func(t *testing.T) []byte {
				t.Helper()
				video := decodableAVCMP4(t)
				stsc := bytes.Index(video, []byte("stsc"))
				require.NotEqual(t, -1, stsc)
				copy(video[stsc:stsc+4], "free")
				return video
			},
		},
		{
			name: "missing chunk offsets",
			build: func(t *testing.T) []byte {
				t.Helper()
				video := decodableAVCMP4(t)
				stco := bytes.Index(video, []byte("stco"))
				require.NotEqual(t, -1, stco)
				copy(video[stco:stco+4], "free")
				return video
			},
		},
		{
			name: "missing media data",
			build: func(t *testing.T) []byte {
				t.Helper()
				video := decodableAVCMP4(t)
				mdat := bytes.Index(video, []byte("mdat"))
				require.NotEqual(t, -1, mdat)
				copy(video[mdat:mdat+4], "free")
				return video
			},
		},
		{
			name: "chunk outside media data",
			build: func(t *testing.T) []byte {
				t.Helper()
				video := decodableAVCMP4(t)
				stco := bytes.Index(video, []byte("stco"))
				require.NotEqual(t, -1, stco)
				binary.BigEndian.PutUint32(video[stco+12:stco+16], uint32(len(video)+1))
				return video
			},
		},
		{
			name: "sample outside media data",
			build: func(t *testing.T) []byte {
				t.Helper()
				video := decodableAVCMP4(t)
				stsz := bytes.Index(video, []byte("stsz"))
				require.NotEqual(t, -1, stsz)
				binary.BigEndian.PutUint32(video[stsz+16:stsz+20], uint32(len(video)))
				return video
			},
		},
		{
			name:  "overlapping video samples",
			build: mp4WithOverlappingVideoChunks,
		},
		{
			name:  "sample-to-chunk run without chunk",
			build: mp4WithUnusedSampleToChunkRun,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			video := test.build(t)
			policy := inspectionPolicy(video, "clip.mp4", "video/mp4")
			policy.MaxPixels = 16 * 16
			policy.MaxFrames = 2
			policy.MaxDurationMS = 1_000

			record := mustInspect(t, bytes.NewReader(video), policy)
			assert.False(t, record.Eligible)
			assert.Equal(t, media.CapabilityReasonMalformed, record.Reason)
		})
	}
}

func mp4WithUnusedSampleToChunkRun(t *testing.T) []byte {
	t.Helper()
	video := decodableAVCMP4(t)
	stsc := bytes.Index(video, []byte("stsc"))
	require.NotEqual(t, -1, stsc)
	boxStart := stsc - 4
	oldSize := int(binary.BigEndian.Uint32(video[boxStart:stsc]))
	require.Equal(t, 28, oldSize)
	replacement := make([]byte, 40)
	binary.BigEndian.PutUint32(replacement[:4], uint32(len(replacement)))
	copy(replacement[4:8], "stsc")
	binary.BigEndian.PutUint32(replacement[12:16], 2)
	copy(replacement[16:28], video[stsc+12:stsc+24])
	binary.BigEndian.PutUint32(replacement[28:32], 2)
	binary.BigEndian.PutUint32(replacement[32:36], 1)
	binary.BigEndian.PutUint32(replacement[36:40], 1)
	video = append(append(append([]byte(nil), video[:boxStart]...), replacement...), video[boxStart+oldSize:]...)
	for _, kind := range []string{"stbl", "minf", "mdia", "trak", "moov"} {
		index := bytes.Index(video, []byte(kind))
		require.GreaterOrEqual(t, index, 4)
		size := binary.BigEndian.Uint32(video[index-4 : index])
		binary.BigEndian.PutUint32(video[index-4:index], size+12)
	}
	stco := bytes.Index(video, []byte("stco"))
	require.NotEqual(t, -1, stco)
	offset := binary.BigEndian.Uint32(video[stco+12 : stco+16])
	binary.BigEndian.PutUint32(video[stco+12:stco+16], offset+12)
	return video
}

func mp4WithOverlappingVideoChunks(t *testing.T) []byte {
	t.Helper()
	video := decodableAVCMP4(t)
	stsc := bytes.Index(video, []byte("stsc"))
	stsz := bytes.Index(video, []byte("stsz"))
	stco := bytes.Index(video, []byte("stco"))
	require.NotEqual(t, -1, stsc)
	require.NotEqual(t, -1, stsz)
	require.NotEqual(t, -1, stco)
	binary.BigEndian.PutUint32(video[stsc+16:stsc+20], 1)
	// Point both chunks at sample 0's 24-byte NAL unit so both ranges are
	// individually decodable and rejection depends solely on overlap detection.
	binary.BigEndian.PutUint32(video[stsz+20:stsz+24], 24)
	oldOffset := binary.BigEndian.Uint32(video[stco+12 : stco+16])
	replacement := make([]byte, 24)
	binary.BigEndian.PutUint32(replacement[:4], uint32(len(replacement)))
	copy(replacement[4:8], "stco")
	binary.BigEndian.PutUint32(replacement[12:16], 2)
	binary.BigEndian.PutUint32(replacement[16:20], oldOffset+4)
	binary.BigEndian.PutUint32(replacement[20:24], oldOffset+4)
	boxStart := stco - 4
	video = append(append(append([]byte(nil), video[:boxStart]...), replacement...), video[boxStart+20:]...)
	for _, kind := range []string{"stbl", "minf", "mdia", "trak", "moov"} {
		index := bytes.Index(video, []byte(kind))
		require.GreaterOrEqual(t, index, 4)
		size := binary.BigEndian.Uint32(video[index-4 : index])
		binary.BigEndian.PutUint32(video[index-4:index], size+4)
	}
	return video
}

// TestInspectCapabilityAcceptsVideoWith64BitChunkOffsets catches a sample
// authority implementation that narrows valid ISO BMFF layouts to stco even
// when an equivalent bounded co64 table is present.
func TestInspectCapabilityAcceptsVideoWith64BitChunkOffsets(t *testing.T) {
	t.Parallel()
	video := mp4With64BitChunkOffsets(t)
	policy := inspectionPolicy(video, "clip.mp4", "video/mp4")
	policy.MaxPixels = 16 * 16
	policy.MaxFrames = 2
	policy.MaxDurationMS = 1_000

	record := mustInspect(t, bytes.NewReader(video), policy)
	require.True(t, record.Eligible, record.Reason)
	assert.Equal(t, int64(2), record.Measurements.Frames)
}

// TestInspectCapabilityRejectsSamplesThatDoNotMatchVideoCodec catches a
// capability gate that proves container tables and codec configuration but
// never verifies that the mapped mdat sample is media for that codec.
func TestInspectCapabilityRejectsSamplesThatDoNotMatchVideoCodec(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name, filename, mediaType string
		data                      []byte
		corrupt                   func([]byte, int)
	}{
		{
			name: "H264", filename: "clip.mov", mediaType: "video/quicktime", data: mediatest.H264MOV(),
			corrupt: func(data []byte, sample int) { clear(data[sample : sample+4]) },
		},
		{
			name: "H265", filename: "clip.mp4", mediaType: "video/mp4", data: mediatest.H265MP4(),
			corrupt: func(data []byte, sample int) { clear(data[sample : sample+4]) },
		},
		{
			name: "VP9", filename: "clip.mp4", mediaType: "video/mp4", data: mediatest.VP9MP4(),
			corrupt: func(data []byte, sample int) { data[sample] &= 0x3f },
		},
		{
			name: "AV1", filename: "clip.mp4", mediaType: "video/mp4", data: mediatest.AV1MP4(),
			corrupt: func(data []byte, sample int) { data[sample] |= 0x80 },
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			sampleOffset := firstMP4SampleOffset(t, testCase.data)
			testCase.corrupt(testCase.data, sampleOffset)
			policy := inspectionPolicy(testCase.data, testCase.filename, testCase.mediaType)
			policy.MaxPixels = 64 * 64
			policy.MaxFrames = 1
			policy.MaxDurationMS = 1_000

			record := mustInspect(t, bytes.NewReader(testCase.data), policy)
			assert.False(t, record.Eligible)
			assert.Equal(t, media.CapabilityReasonMalformed, record.Reason)
		})
	}
}

func TestInspectCapabilityAcceptsMappedDecodableSupportedVideoCodecs(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name, filename, mediaType string
		data                      []byte
		pixels                    int64
	}{
		{name: "H264 MOV", filename: "clip.mov", mediaType: "video/quicktime", data: mediatest.H264MOV(), pixels: 16 * 16},
		{name: "H265 MP4", filename: "clip.mp4", mediaType: "video/mp4", data: mediatest.H265MP4(), pixels: 16 * 16},
		{name: "VP9 MP4", filename: "clip.mp4", mediaType: "video/mp4", data: mediatest.VP9MP4(), pixels: 16 * 16},
		{name: "AV1 MP4", filename: "clip.mp4", mediaType: "video/mp4", data: mediatest.AV1MP4(), pixels: 64 * 64},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			policy := inspectionPolicy(testCase.data, testCase.filename, testCase.mediaType)
			policy.MaxPixels = testCase.pixels
			policy.MaxFrames = 1
			policy.MaxDurationMS = 1_000

			record := mustInspect(t, bytes.NewReader(testCase.data), policy)
			require.True(t, record.Eligible, record.Reason)
			assert.Equal(t, "video", record.MediaFamily)
			assert.Equal(t, int64(1), record.Measurements.Frames)
			assert.Equal(t, int64(1_000), record.Measurements.DurationMS)
		})
	}
}

func TestInspectCapabilityRejectsHeaderOnlyVideoDeclaration(t *testing.T) {
	t.Parallel()
	video := mediatest.MP4(16, 16, 1_000)
	policy := inspectionPolicy(video, "clip.mp4", "video/mp4")
	policy.MaxPixels = 16 * 16
	policy.MaxFrames = 1
	policy.MaxDurationMS = 1_000

	record := mustInspect(t, bytes.NewReader(video), policy)
	assert.False(t, record.Eligible)
	assert.Equal(t, media.CapabilityReasonMalformed, record.Reason)
}

func firstMP4SampleOffset(t *testing.T, data []byte) int {
	t.Helper()
	stco := bytes.Index(data, []byte("stco"))
	require.NotEqual(t, -1, stco)
	offset := uint64(binary.BigEndian.Uint32(data[stco+12 : stco+16]))
	require.Less(t, offset, uint64(len(data)))
	return int(offset)
}

func mp4With64BitChunkOffsets(t *testing.T) []byte {
	t.Helper()
	video := decodableAVCMP4(t)
	stco := bytes.Index(video, []byte("stco"))
	require.NotEqual(t, -1, stco)
	oldOffset := binary.BigEndian.Uint32(video[stco+12 : stco+16])
	replacement := make([]byte, 24)
	binary.BigEndian.PutUint32(replacement[:4], uint32(len(replacement)))
	copy(replacement[4:8], "co64")
	binary.BigEndian.PutUint32(replacement[12:16], 1)
	binary.BigEndian.PutUint64(replacement[16:24], uint64(oldOffset)+4)
	boxStart := stco - 4
	video = append(append(append([]byte(nil), video[:boxStart]...), replacement...), video[boxStart+20:]...)
	for _, kind := range []string{"stbl", "minf", "mdia", "trak", "moov"} {
		index := bytes.Index(video, []byte(kind))
		require.GreaterOrEqual(t, index, 4)
		size := binary.BigEndian.Uint32(video[index-4 : index])
		binary.BigEndian.PutUint32(video[index-4:index], size+4)
	}
	return video
}

// TestInspectCapabilityProvesGeminiMP3Duration catches a regression where
// valid MPEG Layer III frames are left in the unbounded audio family instead
// of contributing their literal, finite duration to capability proof.
func TestInspectCapabilityProvesGeminiMP3Duration(t *testing.T) {
	t.Parallel()
	data := syntheticMP3Frames(10)
	policy := inspectionPolicy(data, "sample.mp3", "audio/mpeg")
	policy.MaxDurationMS = 262

	record := mustInspect(t, bytes.NewReader(data), policy)
	require.True(t, record.Eligible, record.Reason)
	assert.Equal(t, "audio", record.MediaFamily)
	assert.Equal(t, "audio/mpeg", record.MediaType)
	assert.Equal(t, "mp3", record.Format)
	assert.Equal(t, int64(262), record.Measurements.DurationMS)
}

func BenchmarkInspectAudioStreaming(b *testing.B) {
	for _, test := range []struct {
		filename, mediaType string
		data                []byte
	}{
		{"recording.wav", "audio/wav", wavBytes(8_000, 16<<20)},
		{"recording.mp3", "audio/mpeg", syntheticMP3Frames((16 << 20) / 417)},
		{"recording.m4a", "audio/mp4", paddedM4A()},
	} {
		b.Run(test.filename, func(b *testing.B) {
			policy := inspectionPolicy(test.data, test.filename, test.mediaType)
			policy.MaxSourceBytes = media.MaxInspectionSourceBytes
			policy.MaxDurationMS = 24 * 60 * 60 * 1000
			b.SetBytes(int64(len(test.data)))
			b.ReportAllocs()
			for b.Loop() {
				record := mustInspect(b, bytes.NewReader(test.data), policy)
				require.True(b, record.Eligible, record.Reason)
				require.NoError(b, media.ValidateCapabilityRecord(record))
				assert.Equal(b, policy.ExpectedBytes, record.SourceBytes)
				assert.Equal(b, policy.ExpectedSHA256, record.SourceSHA256)
			}
		})
	}
}

func TestInspectAudioValidatesCompleteStream(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		filename, mediaType string
		data                []byte
	}{
		{"recording.wav", "audio/wav", mediatest.WAV()},
		{"recording.mp3", "audio/mpeg", mediatest.MP3()},
		{"recording.m4a", "audio/mp4", mediatest.M4A("mp4a")},
	} {
		t.Run(test.filename, func(t *testing.T) {
			policy := inspectionPolicy(test.data, test.filename, test.mediaType)
			policy.MaxDurationMS = 1_000
			t.Run("digest includes skipped payload", func(t *testing.T) {
				changed := slices.Clone(test.data)
				changed[len(changed)-1] ^= 1
				_, err := media.InspectCapability(t.Context(), bytes.NewReader(changed), policy)
				require.ErrorContains(t, err, "SHA-256")
			})
			t.Run("truncated payload", func(t *testing.T) {
				_, err := media.InspectCapability(t.Context(), bytes.NewReader(test.data[:len(test.data)-1]), policy)
				require.ErrorContains(t, err, "byte length")
			})
			t.Run("source ceiling", func(t *testing.T) {
				policy.MaxSourceBytes = policy.ExpectedBytes
				reader := io.MultiReader(bytes.NewReader(test.data), strings.NewReader("extra"))
				record := mustInspect(t, reader, policy)
				require.False(t, record.Eligible)
				require.Equal(t, media.CapabilityReasonSourceBytes, record.Reason)
			})
			t.Run("source read failure", func(t *testing.T) {
				failure := errors.New("synthetic source read failure")
				reader := io.MultiReader(bytes.NewReader(test.data[:12]), iotest.ErrReader(failure))
				_, err := media.InspectCapability(t.Context(), reader, policy)
				require.ErrorIs(t, err, failure)
			})
			t.Run("final bytes with read failure", func(t *testing.T) {
				reader := iotest.DataErrReader(iotest.TimeoutReader(bytes.NewReader(test.data)))
				_, err := media.InspectCapability(t.Context(), reader, policy)
				require.ErrorIs(t, err, iotest.ErrTimeout)
			})
		})
	}
}

func TestInspectCapabilityProvesRealMP3WithBoundedID3Tags(t *testing.T) {
	t.Parallel()
	audio := mediatest.MP3()
	id3v2 := append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, 4}, []byte("TEST")...)
	id3v1 := make([]byte, 128)
	copy(id3v1, "TAG")
	tagged := slices.Concat(id3v2, audio, id3v1)

	barePolicy := inspectionPolicy(audio, "sample.mp3", "audio/mpeg")
	barePolicy.MaxDurationMS = 1_000
	bare := mustInspect(t, bytes.NewReader(audio), barePolicy)
	require.True(t, bare.Eligible, bare.Reason)

	taggedPolicy := inspectionPolicy(tagged, "sample.mp3", "audio/mpeg")
	taggedPolicy.MaxDurationMS = 1_000
	withTags := mustInspect(t, bytes.NewReader(tagged), taggedPolicy)
	require.True(t, withTags.Eligible, withTags.Reason)
	assert.Equal(t, bare.Measurements.DurationMS, withTags.Measurements.DurationMS)

	for _, testCase := range []struct {
		name string
		tag  []byte
	}{
		{name: "truncated header", tag: []byte("ID3\x04\x00")},
		{name: "unknown version", tag: []byte{'I', 'D', '3', 5, 0, 0, 0, 0, 0, 0}},
		{name: "unknown flags", tag: []byte{'I', 'D', '3', 4, 0, 1, 0, 0, 0, 0}},
		{name: "non synchsafe size", tag: []byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0x80, 0}},
		{name: "declared body exceeds input", tag: []byte{'I', 'D', '3', 4, 0, 0, 0, 0, 4, 0}},
		{name: "declared body exceeds tag bound", tag: []byte{'I', 'D', '3', 4, 0, 0, 0, 0x40, 0, 1}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := append(append([]byte(nil), testCase.tag...), audio...)
			policy := inspectionPolicy(candidate, "sample.mp3", "audio/mpeg")
			policy.MaxDurationMS = 1_000
			record, inspectErr := media.InspectCapability(t.Context(), bytes.NewReader(candidate), policy)
			require.NoError(t, inspectErr)
			assert.False(t, record.Eligible)
			assert.Equal(t, media.CapabilityReasonMalformed, record.Reason)
		})
	}
}

// TestInspectCapabilityProvesGeminiQuickTimeVideo catches an identity check
// that rejects a locally verified MOV merely because detection normalizes it
// to the shared video/mp4 media type and mp4 format.
func TestInspectCapabilityProvesGeminiQuickTimeVideo(t *testing.T) {
	t.Parallel()
	data := quickTimeH264MP4()
	policy := inspectionPolicy(data, "clip.mov", "video/quicktime")
	policy.MaxPixels = 16 * 16
	policy.MaxFrames = 1
	policy.MaxDurationMS = 1_000

	record := mustInspect(t, bytes.NewReader(data), policy)
	require.True(t, record.Eligible, record.Reason)
	assert.Equal(t, "video", record.MediaFamily)
	assert.Equal(t, "video/quicktime", record.MediaType)
	assert.Equal(t, "mp4", record.Format)
}

func TestInspectCapabilityRejectsMP4ClaimingQuickTimeIdentity(t *testing.T) {
	t.Parallel()
	// This clip is admitted when declared as MP4, so only the identity check rejects it.
	data := mediatest.H265MP4()
	policy := inspectionPolicy(data, "clip.mov", "video/quicktime")
	policy.MaxPixels = 16 * 16
	policy.MaxFrames = 1
	policy.MaxDurationMS = 1_000

	record := mustInspect(t, bytes.NewReader(data), policy)
	assert.False(t, record.Eligible)
	assert.Equal(t, media.CapabilityReasonMalformed, record.Reason)
}

// TestInspectCapabilityRejectsUnboundedOrOverlongGeminiMP3 catches a parser
// that accepts mixed frame streams or fails to enforce their derived duration.
func TestInspectCapabilityRejectsUnboundedOrOverlongGeminiMP3(t *testing.T) {
	t.Parallel()
	t.Run("mixed MPEG versions are malformed", func(t *testing.T) {
		data := syntheticMP3Frames(2)
		data[417+1] = 0xf3 // MPEG-2 Layer III, unlike the preceding MPEG-1 frame.
		policy := inspectionPolicy(data, "sample.mp3", "audio/mpeg")
		policy.MaxDurationMS = 1_000

		record := mustInspect(t, bytes.NewReader(data), policy)
		assert.False(t, record.Eligible)
		assert.Equal(t, media.CapabilityReasonMalformed, record.Reason)
	})

	t.Run("MPEG-2.5 cannot reset the stream identity", func(t *testing.T) {
		data := append(syntheticMPEG25Frame(), syntheticMP3Frames(1)...)
		policy := inspectionPolicy(data, "sample.mp3", "audio/mpeg")
		policy.MaxDurationMS = 1_000

		record := mustInspect(t, bytes.NewReader(data), policy)
		assert.False(t, record.Eligible)
		assert.Equal(t, media.CapabilityReasonMalformed, record.Reason)
	})

	t.Run("reserved emphasis is malformed", func(t *testing.T) {
		data := syntheticMP3Frames(1)
		data[3] = 0x02
		policy := inspectionPolicy(data, "sample.mp3", "audio/mpeg")
		policy.MaxDurationMS = 1_000

		record := mustInspect(t, bytes.NewReader(data), policy)
		assert.False(t, record.Eligible)
		assert.Equal(t, media.CapabilityReasonMalformed, record.Reason)
	})

	t.Run("duration above the policy is rejected", func(t *testing.T) {
		data := syntheticMP3Frames(4)
		policy := inspectionPolicy(data, "sample.mp3", "audio/mpeg")
		policy.MaxDurationMS = 100

		record := mustInspect(t, bytes.NewReader(data), policy)
		assert.False(t, record.Eligible)
		assert.Equal(t, media.CapabilityReasonVisualBounds, record.Reason)
		assert.Equal(t, int64(105), record.Measurements.DurationMS)
	})
}

func inspectionPolicy(data []byte, filename, mediaType string) media.InspectionPolicy {
	return media.InspectionPolicy{
		Filename: filename, DeclaredMediaType: mediaType,
		ExpectedBytes: int64(len(data)), ExpectedSHA256: sha256Hex(data),
		DescriptorFingerprint: strings.Repeat("a", 64), ProfileFingerprint: strings.Repeat("b", 64),
		DisclosureFingerprint: strings.Repeat("c", 64), InputKind: document.RenditionInputOriginalFile,
		MaxSourceBytes: 1 << 20, MaxExpandedBytes: 1 << 20, MaxEntryBytes: 1 << 20,
		MaxEntries: 100, MaxNestingDepth: 1, MaxTextLines: 1_000, MaxCharacters: 1 << 20,
		MaxPages: 100, MaxSlides: 100, MaxSheets: 100, MaxCells: 10_000, MaxSpineItems: 1_000, MaxResources: 10_000,
	}
}

func syntheticMP3Frames(count int) []byte {
	const frameBytes = 417 // MPEG-1 Layer III, 128 kbps, 44.1 kHz, no padding.
	frames := make([]byte, count*frameBytes)
	for offset := 0; offset < len(frames); offset += frameBytes {
		frames[offset], frames[offset+1], frames[offset+2], frames[offset+3] = 0xff, 0xfb, 0x90, 0
	}
	return frames
}

func syntheticMPEG25Frame() []byte {
	const frameBytes = 522 // MPEG-2.5 Layer III, 80 kbps, 11.025 kHz, no padding.
	frame := make([]byte, frameBytes)
	frame[0], frame[1], frame[2], frame[3] = 0xff, 0xe3, 0x90, 0
	return frame
}

type zipEntry struct{ name, body string }

func validPPTXEntries(extra ...zipEntry) []zipEntry {
	return append([]zipEntry{
		{name: "[Content_Types].xml", body: `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/ppt/presentation.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"/></Types>`},
		{name: "ppt/presentation.xml", body: `<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"/>`},
	}, extra...)
}

func validXLSXEntries(extra ...zipEntry) []zipEntry {
	return append([]zipEntry{
		{name: "[Content_Types].xml", body: `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/></Types>`},
		{name: "xl/workbook.xml", body: `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"/>`},
	}, extra...)
}

func validEPUBEntries(extra ...zipEntry) []zipEntry {
	return append([]zipEntry{
		{name: "mimetype", body: "application/epub+zip"},
		{name: "META-INF/container.xml", body: `<container xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="OPS/content.opf"/></rootfiles></container>`},
	}, extra...)
}

func zipBytes(t *testing.T, entries []zipEntry) []byte {
	t.Helper()
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for _, entry := range entries {
		w, err := zw.Create(entry.name)
		require.NoError(t, err)
		_, err = w.Write([]byte(entry.body))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return out.Bytes()
}

func sha256Hex(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func wavBytes(byteRate, dataBytes uint32) []byte {
	data := make([]byte, 44+dataBytes)
	copy(data[0:4], "RIFF")
	binary.LittleEndian.PutUint32(data[4:8], uint32(len(data)-8)) // #nosec G115 -- synthetic fixture is bounded
	copy(data[8:12], "WAVE")
	copy(data[12:16], "fmt ")
	binary.LittleEndian.PutUint32(data[16:20], 16)
	binary.LittleEndian.PutUint16(data[20:22], 1)
	binary.LittleEndian.PutUint16(data[22:24], 1)
	binary.LittleEndian.PutUint32(data[24:28], byteRate)
	binary.LittleEndian.PutUint32(data[28:32], byteRate)
	binary.LittleEndian.PutUint16(data[32:34], 1)
	binary.LittleEndian.PutUint16(data[34:36], 8)
	copy(data[36:40], "data")
	binary.LittleEndian.PutUint32(data[40:44], dataBytes)
	return data
}

func syntheticPDF(label string) []byte {
	return syntheticPDFPages(1, label)
}

func syntheticPDFPages(pageCount int, label string) []byte {
	kids := make([]string, 0, pageCount)
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R /Note (/Type /Page in a string) >>",
		"",
	}
	for index := range pageCount {
		kids = append(kids, fmt.Sprintf("%d 0 R", index+3))
		objects = append(objects, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>")
	}
	objects[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), pageCount)
	objects = append(objects,
		"<< /Type /Page /Parent 2 0 R /Note (orphan page object) >>",
		"<< /Length 11 >>\nstream\n/Type /Page\nendstream",
	)
	return syntheticPDFObjects(label, objects)
}

func syntheticDeepPDF(depth int) []byte {
	objects := make([]string, 0, depth+2)
	objects = append(objects, "<< /Type /Catalog /Pages 2 0 R >>")
	for index := range depth {
		number := index + 2
		child := number + 1
		parent := ""
		if index != 0 {
			parent = fmt.Sprintf(" /Parent %d 0 R", number-1)
		}
		objects = append(objects, fmt.Sprintf(
			"<< /Type /Pages /Kids [%d 0 R] /Count 1%s >>", child, parent))
	}
	objects = append(objects, fmt.Sprintf(
		"<< /Type /Page /Parent %d 0 R /MediaBox [0 0 612 792] >>", depth+1))
	return syntheticPDFObjects("deep", objects)
}

func syntheticPDFObjects(label string, objects []string, extraDefinitions ...string) []byte {
	var output bytes.Buffer
	_, _ = fmt.Fprintf(&output, "%%PDF-1.4\n%%%x\n", label)
	offsets := make([]int, len(objects))
	for index, object := range objects {
		offsets[index] = output.Len()
		_, _ = fmt.Fprintf(&output, "%d 0 obj\n%s\nendobj\n", index+1, object)
	}
	for _, definition := range extraDefinitions {
		_, _ = output.WriteString(definition)
	}
	xref := output.Len()
	_, _ = fmt.Fprintf(&output, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		_, _ = fmt.Fprintf(&output, "%010d 00000 n \n", offset)
	}
	_, _ = fmt.Fprintf(&output,
		"trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return output.Bytes()
}

// Public integrity checksums do not grant permission to alter an inspected
// decision's measured bounds or downstream authority.
func TestUploadCapabilityRejectsRechecksummedInspectionChanges(t *testing.T) {
	data := mediatest.PNG(1, 1, color.Black)
	policy := inspectionPolicy(data, "synthetic.png", "image/png")
	policy.MaxPixels, policy.MaxFrames = 100, 10
	record := mustInspect(t, bytes.NewReader(data), policy)
	require.True(t, record.Eligible)
	_, local := record.UploadCapability().Facts()
	require.True(t, local, "unchanged inspection authorizes its exact source")
	for _, tc := range []struct {
		name   string
		change func(*media.CapabilityRecord)
	}{
		{"measurements", func(record *media.CapabilityRecord) { record.Measurements.Pixels++ }},
		{"policy limits", func(record *media.CapabilityRecord) { record.Policy.MaxPixels++ }},
		{"descriptor binding", func(record *media.CapabilityRecord) {
			record.DescriptorFingerprint = strings.Repeat("f", 64)
			record.Policy.DescriptorFingerprint = record.DescriptorFingerprint
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := record
			tc.change(&changed)
			encoded, err := json.Marshal(changed.Policy, json.Deterministic(true))
			require.NoError(t, err)
			changed.PolicyFingerprint = sha256Hex(encoded)
			changed.Checksum = ""
			encoded, err = json.Marshal(changed, json.Deterministic(true))
			require.NoError(t, err)
			changed.Checksum = sha256Hex(encoded)
			require.NoError(t, media.ValidateCapabilityRecord(changed), "portable integrity remains valid")
			_, local := changed.InspectionPolicy()
			assert.False(t, local, "changed record cannot authorize reinspection")
			_, local = changed.UploadCapability().Facts()
			assert.False(t, local, "changed facts cannot authorize a provider upload")
		})
	}
}

// Marker bits precede the profile and frame flags. Vary the lower bits to
// check marker validation, without asserting complete codec decodability.
func TestInspectCapabilityChecksVP9HighFrameMarkerBits(t *testing.T) {
	for _, tc := range []struct {
		header   byte
		eligible bool
	}{
		{0x80, true}, {0x81, true}, {0x82, true}, {0x83, true},
		{0x02, false}, {0x42, false}, {0xc2, false},
	} {
		t.Run(fmt.Sprintf("header_%02x", tc.header), func(t *testing.T) {
			data := mediatest.VP9MP4()
			data[firstMP4SampleOffset(t, data)] = tc.header
			policy := inspectionPolicy(data, "synthetic.mp4", "video/mp4")
			policy.MaxPixels = 16 * 16
			policy.MaxFrames = 1
			policy.MaxDurationMS = 1_000
			record := mustInspect(t, bytes.NewReader(data), policy)
			assert.Equal(t, tc.eligible, record.Eligible, record.Reason)
		})
	}
}

// Local decoy samples cannot authorize a video whose sample descriptions refer
// to another data source. Metadata remains available without upload authority.
func TestInspectCapabilityRequiresLocalMP4DataReferences(t *testing.T) {
	for _, scenario := range []string{"local", "external URL", "local URL with location", "unsupported reference", "missing table", "duplicate table", "wrong count", "zero index", "out of range index", "local nonvisual first", "external nonvisual first"} {
		t.Run(scenario, func(t *testing.T) {
			data := mediatest.H265MP4()
			if strings.HasSuffix(scenario, "nonvisual first") {
				// This track exercises common sample-reference handling, not audio decoding.
				trackIndex := bytes.Index(data, []byte("trak"))
				size := int(binary.BigEndian.Uint32(data[trackIndex-4 : trackIndex]))
				nonvisual := append([]byte(nil), data[trackIndex-4:trackIndex-4+size]...)
				tkhd := mp4TestBoxPayload(t, nonvisual, "tkhd")
				clear(tkhd[len(tkhd)-8:])
				binary.BigEndian.PutUint32(tkhd[12:16], 2)
				copy(mp4TestBoxPayload(t, nonvisual, "hdlr")[8:12], "soun")
				entry := bytes.Index(nonvisual, []byte("hvc1"))
				copy(nonvisual[entry:entry+4], "mp4a")
				data = slices.Concat(data[:trackIndex-4], nonvisual, data[trackIndex-4:])
				moov := bytes.Index(data, []byte("moov"))
				binary.BigEndian.PutUint32(data[moov-4:moov], binary.BigEndian.Uint32(data[moov-4:moov])+uint32(len(nonvisual)))
				for offset := 0; ; {
					index := bytes.Index(data[offset:], []byte("stco"))
					if index < 0 {
						break
					}
					index += offset
					binary.BigEndian.PutUint32(data[index+12:index+16], binary.BigEndian.Uint32(data[index+12:index+16])+uint32(len(nonvisual)))
					offset = index + 4
				}
			}
			original := append([]byte(nil), data[firstMP4SampleOffset(t, data):]...)
			urlIndex := bytes.Index(data, []byte("url "))
			drefIndex := bytes.Index(data, []byte("dref"))
			entryIndex := bytes.Index(data, []byte("hvc1"))
			require.Positive(t, urlIndex)
			require.Positive(t, drefIndex)
			require.Positive(t, entryIndex)
			var insertion []byte
			var position int
			var ancestors []string
			switch scenario {
			case "external URL", "local URL with location", "external nonvisual first":
				insertion = []byte("https://example.invalid/synthetic-video.mp4\x00")
				position = urlIndex + 8
				ancestors = []string{"url ", "dref", "dinf", "minf", "mdia", "trak", "moov"}
				if scenario == "external URL" || scenario == "external nonvisual first" {
					clear(data[urlIndex+4 : urlIndex+8])
				}
			case "unsupported reference":
				copy(data[urlIndex:urlIndex+4], "alis")
			case "missing table":
				index := bytes.Index(data, []byte("dinf"))
				require.Positive(t, index)
				copy(data[index:index+4], "free")
			case "duplicate table":
				size := int(binary.BigEndian.Uint32(data[drefIndex-4 : drefIndex]))
				insertion = append([]byte(nil), data[drefIndex-4:drefIndex-4+size]...)
				position = drefIndex - 4 + size
				ancestors = []string{"dinf", "minf", "mdia", "trak", "moov"}
			case "wrong count":
				binary.BigEndian.PutUint32(data[drefIndex+8:drefIndex+12], 2)
			case "zero index":
				binary.BigEndian.PutUint16(data[entryIndex+10:entryIndex+12], 0)
			case "out of range index":
				binary.BigEndian.PutUint16(data[entryIndex+10:entryIndex+12], 2)
			}
			if len(insertion) > 0 {
				data = append(append(append([]byte(nil), data[:position]...), insertion...), data[position:]...)
				for _, kind := range ancestors {
					index := bytes.Index(data, []byte(kind))
					size := binary.BigEndian.Uint32(data[index-4 : index])
					binary.BigEndian.PutUint32(data[index-4:index], size+uint32(len(insertion)))
				}
				for offset := 0; ; {
					index := bytes.Index(data[offset:], []byte("stco"))
					if index < 0 {
						break
					}
					index += offset
					binary.BigEndian.PutUint32(data[index+12:index+16], binary.BigEndian.Uint32(data[index+12:index+16])+uint32(len(insertion)))
					offset = index + 4
				}
			}
			require.Equal(t, original, data[firstMP4SampleOffset(t, data):], "local samples are unchanged")
			metadata := mustDetect(t, data, "video/mp4")
			assert.Equal(t, int64(16), metadata.Width)
			policy := inspectionPolicy(data, "synthetic.mp4", "video/mp4")
			policy.MaxPixels, policy.MaxFrames, policy.MaxDurationMS = 16*16, 1, 1_000
			record := mustInspect(t, bytes.NewReader(data), policy)
			assert.Equal(t, scenario == "local" || scenario == "local nonvisual first", record.Eligible)
			_, authority := record.UploadCapability().Facts()
			assert.Equal(t, scenario == "local" || scenario == "local nonvisual first", authority)
		})
	}
}

func paddedM4A() []byte {
	data := mediatest.M4A("mp4a")
	movie := bytes.Index(data, []byte("moov")) - 4
	padded := slices.Concat(data[:movie], make([]byte, 16<<20), data[movie:])
	mdat := bytes.Index(padded, []byte("mdat")) - 4
	binary.BigEndian.PutUint32(padded[mdat:mdat+4], (16<<20)+12)
	return padded
}

func TestCountPDFPages(t *testing.T) {
	plain := syntheticPDFPages(3, "page count")
	ownerOnly, err := mediatest.EncryptPDF(t.Context(), plain, "", "owner", 128)
	require.NoError(t, err)
	pages, err := media.CountPDFPages(t.Context(), ownerOnly)
	require.NoError(t, err)
	require.Equal(t, int64(3), pages)
}

func TestInspectPasswordProtectedPDF(t *testing.T) {
	source, err := mediatest.EncryptedPDF(t.Context(), "open", "owner", 128)
	require.NoError(t, err)
	ownerOnly, err := mediatest.EncryptedPDF(t.Context(), "", "owner", 128)
	require.NoError(t, err)
	for _, tc := range []struct {
		name      string
		data      []byte
		unlock    bool
		passwords []string
		reason    media.CapabilityReason
	}{
		{"unsupported", source, false, nil, media.CapabilityReasonEncryptedContainer},
		{"no file", source, true, nil, media.CapabilityReasonPDFPasswordRequired},
		{"wrong password", source, true, []string{"wrong"}, media.CapabilityReasonPDFPasswordRequired},
		{"owner-only no file", ownerOnly, true, nil, media.CapabilityReasonPDFPasswordRequired},
		{"owner-only empty file", ownerOnly, true, []string{}, media.CapabilityReasonEligible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := inspectionPolicy(tc.data, "statement.pdf", "application/pdf")
			policy.UnlockPDF, policy.PDFPasswords = tc.unlock, tc.passwords
			record := mustInspect(t, bytes.NewReader(tc.data), policy)
			require.Equal(t, tc.reason, record.Reason)
			require.Nil(t, record.Policy.PDFPasswords)
		})
	}
	policy := inspectionPolicy(source, "statement.pdf", "application/pdf")
	policy.UnlockPDF, policy.PDFPasswords = true, []string{"wrong", "open"}
	record := mustInspect(t, bytes.NewReader(source), policy)
	require.True(t, record.Eligible, "%+v", record)
	require.Nil(t, record.Policy.PDFPasswords)
	selected, ok := record.UploadCapability().PDFPassword()
	require.True(t, ok)
	require.Equal(t, "open", selected)
	policy.PDFPasswords = []string{"owner"}
	other := mustInspect(t, bytes.NewReader(source), policy)
	require.True(t, other.Eligible)
	require.Equal(t, record.Checksum, other.Checksum)
}

func TestInspectCapabilityCanceledPDF(t *testing.T) {
	data := mediatest.PDF()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := media.InspectCapability(ctx, bytes.NewReader(data), inspectionPolicy(data, "source.pdf", "application/pdf"))
	require.ErrorIs(t, err, context.Canceled)
}

func TestInspectPDFTextOnlyAdmission(t *testing.T) {
	for _, filter := range []string{"DCTDecode", "JBIG2Decode", "JPXDecode", "indirect JPEG subtype"} {
		t.Run(filter, func(t *testing.T) {
			var data []byte
			if filter == "indirect JPEG subtype" {
				data = mediatest.PDFTextPages([]string{"synthetic invoice"}, true)
			} else {
				catalog := "<< /Type /Catalog /Pages 2 0 R >>"
				if filter == "DCTDecode" {
					catalog = "<< /Type /Catalog /Pages 2 0 R /OpenAction << /S /URI /URI (https://example.org) >> >>"
				}
				imageFormat := "/ColorSpace /DeviceRGB /BitsPerComponent 8"
				if filter == "JBIG2Decode" {
					imageFormat = "/ColorSpace /DeviceGray /BitsPerComponent 1"
				}
				data = mediatest.PDFObjects("opaque image", []string{
					catalog,
					"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
					"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /XObject << /Im 4 0 R >> >> >>",
					"<< /Type /XObject /Subtype /Image /Width 1 /Height 1 " + imageFormat + " /Filter /" + filter + " /Length 4 >>\nstream\ndata\nendstream",
				})
			}
			policy := inspectionPolicy(data, "image.pdf", "application/pdf")
			before := mustInspect(t, bytes.NewReader(data), policy)
			defaultReason := map[string]media.CapabilityReason{
				"DCTDecode":             media.CapabilityReasonExternalReference,
				"JBIG2Decode":           media.CapabilityReasonMalformed,
				"JPXDecode":             media.CapabilityReasonMalformed,
				"indirect JPEG subtype": media.CapabilityReasonEligible,
			}[filter]
			require.Equal(t, defaultReason, before.Reason)
			if filter == "DCTDecode" {
				encoded, err := json.Marshal(policy, json.Deterministic(true))
				require.NoError(t, err)
				assert.NotContains(t, string(encoded), `"pdf_text_only"`, "zero-valued admission policy must preserve existing fingerprints")
			}
			policy.PDFTextOnly = true
			after := mustInspect(t, bytes.NewReader(data), policy)
			require.True(t, after.Eligible, "%+v", after)
			if filter == "DCTDecode" {
				require.NotEqual(t, before.PolicyFingerprint, after.PolicyFingerprint)
			}
			require.Equal(t, int64(1), after.Measurements.Pages)
			if filter != "indirect JPEG subtype" {
				policy.MaxEntryBytes = 1
				bounded := mustInspect(t, bytes.NewReader(data), policy)
				require.False(t, bounded.Eligible)
			}
		})
	}
}

func TestInspectPDFImageStreamsAdmission(t *testing.T) {
	data := mediatest.PDFTextPages([]string{"synthetic"}, true)
	policy := inspectionPolicy(data, "image.pdf", "application/pdf")
	before := mustInspect(t, bytes.NewReader(data), policy)
	require.True(t, before.Eligible, "%+v", before)
	encoded, err := json.Marshal(policy, json.Deterministic(true))
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "pdf_image_streams")
	policy.PDFImageStreams = true
	after := mustInspect(t, bytes.NewReader(data), policy)
	require.True(t, after.Eligible, "%+v", after)
	require.NotEqual(t, before.PolicyFingerprint, after.PolicyFingerprint)

	// Original-file embeddings pass image streams through unread; default
	// inspection reads the JPEG frame header and rejects an invalid one.
	invalid := scannedPDF([]string{jpegImageObject([]byte("data"), 64, 64)}, [][]int{{0}})
	policy = inspectionPolicy(invalid, "image.pdf", "application/pdf")
	record := mustInspect(t, bytes.NewReader(invalid), policy)
	require.Equal(t, media.CapabilityReasonMalformed, record.Reason)
	policy.PDFImageStreams = true
	record = mustInspect(t, bytes.NewReader(invalid), policy)
	require.True(t, record.Eligible, "%+v", record)
}

func jpegImageObject(data []byte, width, height int) string {
	return fmt.Sprintf("<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceRGB /BitsPerComponent 8 /Filter /DCTDecode /Length %d >>\nstream\n%s\nendstream", width, height, len(data), data)
}

// a4JPEGHeader is SOI and a baseline frame header declaring a 2480×3508 RGB
// image (A4 at 300 DPI, 26,099,520 decoded bytes) without scan data.
var a4JPEGHeader = []byte{0xFF, 0xD8, 0xFF, 0xC0, 0, 17, 8, 0x0D, 0xB4, 0x09, 0xB0, 3, 1, 0x11, 0, 2, 0x11, 0, 3, 0x11, 0}

// scannedPDF writes the image objects as objects 3 onward and one page per
// element of pages, each painting the listed image indexes.
func scannedPDF(images []string, pages [][]int) []byte {
	objects := append([]string{"<< /Type /Catalog /Pages 2 0 R >>", ""}, images...)
	kids := make([]string, 0, len(pages))
	for _, painted := range pages {
		resources := make([]string, 0, len(painted))
		for _, index := range painted {
			resources = append(resources, fmt.Sprintf("/Im%d %d 0 R", index, index+3))
		}
		kids = append(kids, fmt.Sprintf("%d 0 R", len(objects)+1))
		objects = append(objects, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /XObject << "+strings.Join(resources, " ")+" >> >> >>")
	}
	objects[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pages))
	return mediatest.PDFObjects("synthetic scan", objects)
}

func TestInspectPDFAdmitsJBIG2AndJPXScans(t *testing.T) {
	// An embedded JBIG2 stream with one page information segment for an A4
	// page at 600 DPI (4,349,920 one-bit bytes), and a JPEG 2000 codestream
	// declaring the same page at 300 DPI in RGB (26,099,520 bytes).
	jbig2 := []byte{0, 0, 0, 0, 48, 0, 1, 0, 0, 0, 19, 0, 0, 0x13, 0x60, 0, 0, 0x1B, 0x68, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	jpx := []byte{0xFF, 0x4F, 0xFF, 0x51, 0, 47, 0, 0}
	for _, value := range []uint32{2480, 3508, 0, 0, 2480, 3508, 0, 0} {
		jpx = binary.BigEndian.AppendUint32(jpx, value)
	}
	jpx = append(jpx, 0, 3, 7, 1, 1, 7, 1, 1, 7, 1, 1)
	for _, tc := range []struct {
		name, object string
		raster       int64
	}{
		{"JBIG2", fmt.Sprintf("<< /Type /XObject /Subtype /Image /Width 4960 /Height 7016 /ColorSpace /DeviceGray /BitsPerComponent 1 /Filter /JBIG2Decode /Length %d >>\nstream\n%s\nendstream", len(jbig2), jbig2), 4_349_920},
		{"JPEG 2000", fmt.Sprintf("<< /Type /XObject /Subtype /Image /Width 2480 /Height 3508 /Filter /JPXDecode /Length %d >>\nstream\n%s\nendstream", len(jpx), jpx), 26_099_520},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := scannedPDF([]string{tc.object}, [][]int{{0}})
			policy := inspectionPolicy(data, "scan.pdf", "application/pdf")
			policy.MaxSourceBytes, policy.MaxExpandedBytes, policy.MaxEntryBytes = 64<<20, 64<<20, 64<<20
			record := mustInspect(t, bytes.NewReader(data), policy)
			require.True(t, record.Eligible, "%+v", record)
			require.Equal(t, tc.raster, record.Measurements.MaxEntryBytes)
			policy.MaxEntryBytes = tc.raster - 1
			record = mustInspect(t, bytes.NewReader(data), policy)
			require.Equal(t, media.CapabilityReasonEntryBytes, record.Reason)
		})
	}
}

func TestInspectPDFBoundsJPEGImageRasters(t *testing.T) {
	square := mediatest.JPEG(64, 64, color.White) // 12,288 decoded bytes.
	inspect := func(t *testing.T, data []byte, configure func(*media.InspectionPolicy)) media.CapabilityRecord {
		t.Helper()
		policy := inspectionPolicy(data, "scan.pdf", "application/pdf")
		if configure != nil {
			configure(&policy)
		}
		record := mustInspect(t, bytes.NewReader(data), policy)
		return record
	}
	t.Run("eligible at the declared raster", func(t *testing.T) {
		data := scannedPDF([]string{jpegImageObject(square, 64, 64)}, [][]int{{0}})
		record := inspect(t, data, func(policy *media.InspectionPolicy) { policy.MaxEntryBytes = 12_288 })
		require.True(t, record.Eligible, "%+v", record)
		require.Equal(t, int64(12_288), record.Measurements.MaxEntryBytes)
		require.Equal(t, int64(len(square)), record.Measurements.ExpandedBytes)
		record = inspect(t, data, func(policy *media.InspectionPolicy) { policy.MaxEntryBytes = 12_287 })
		require.Equal(t, media.CapabilityReasonEntryBytes, record.Reason)
	})
	t.Run("dimension mismatch is malformed", func(t *testing.T) {
		record := inspect(t, scannedPDF([]string{jpegImageObject(square, 65, 64)}, [][]int{{0}}), nil)
		require.Equal(t, media.CapabilityReasonMalformed, record.Reason)
	})
	t.Run("height from a later DNL marker is unbounded", func(t *testing.T) {
		dnl := bytes.Clone(a4JPEGHeader)
		dnl[7], dnl[8] = 0, 0
		record := inspect(t, scannedPDF([]string{jpegImageObject(dnl, 2480, 3508)}, [][]int{{0}}), nil)
		require.Equal(t, media.CapabilityReasonUnboundedFamily, record.Reason)
	})
	t.Run("one page cannot carry seven A4 colour images", func(t *testing.T) {
		images := slices.Repeat([]string{jpegImageObject(a4JPEGHeader, 2480, 3508)}, 7)
		sixth := scannedPDF(images[:6], [][]int{{0, 1, 2, 3, 4, 5}})
		seventh := scannedPDF(images, [][]int{{0, 1, 2, 3, 4, 5, 6}})
		limit := func(policy *media.InspectionPolicy) {
			policy.MaxSourceBytes, policy.MaxExpandedBytes, policy.MaxEntryBytes = 64<<20, 64<<20, 64<<20
		}
		require.True(t, inspect(t, sixth, limit).Eligible)
		require.Equal(t, media.CapabilityReasonVisualBounds, inspect(t, seventh, limit).Reason)
	})
	t.Run("encrypted scan unlocks, seals and reinspects", func(t *testing.T) {
		scan := scannedPDF([]string{jpegImageObject(square, 64, 64)}, [][]int{{0}})
		encrypted, err := mediatest.EncryptPDF(t.Context(), scan, "open", "owner", 128)
		require.NoError(t, err)
		require.Equal(t, media.CapabilityReasonEncryptedContainer, inspect(t, encrypted, nil).Reason)
		// AuthorizePDF unlocks with the password list, then the spool
		// reinspects the sealed bytes and requires an identical record.
		sealed := mediatest.AuthorizePDF(t, encrypted, document.AuthorizedUploadMetadata{
			Filename: "scan.pdf", SHA256: sha256Hex(encrypted),
		}, &document.RenditionAuthorization{DescriptorFingerprint: strings.Repeat("a", 64)})
		got, err := io.ReadAll(sealed)
		require.NoError(t, err)
		require.Equal(t, encrypted, got)
		require.Equal(t, "pdf", sealed.Metadata().MediaFamily)
	})
}
