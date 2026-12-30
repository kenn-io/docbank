package pdfproduction

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
)

// searchTextPDF draws content in a fixed-width font whose bytes map to the
// given Unicode code points, with any extra objects numbered from 7.
func searchTextPDF(content string, unicode map[byte]string, catalog, page string, extra ...string) []byte {
	var mapping strings.Builder
	for code := byte(' '); code < 127; code++ {
		to := fmt.Sprintf("%04X", code)
		if replacement := unicode[code]; replacement != "" {
			to = replacement
		}
		fmt.Fprintf(&mapping, "<%02X> <%s>\n", code, to)
	}
	cmap := "/CIDInit /ProcSet findresource begin 12 dict begin begincmap /CMapType 2 def 1 begincodespacerange <00> <FF> endcodespacerange 95 beginbfchar\n" +
		mapping.String() + "endbfchar endcmap CMapName currentdict /CMap defineresource pop end end"
	return mediatest.PDFObjects("synthetic search text", append([]string{
		"<< /Type /Catalog /Pages 2 0 R " + catalog + " >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 200] /Resources << /Font << /F1 5 0 R >> /XObject << /Scan 6 0 R >> >> /Contents 4 0 R " + page + " >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /FirstChar 32 /LastChar 126 /Widths [" + strings.Repeat("600 ", 95) + "] /ToUnicode << /Length 0 >> >>",
		"<< /Type /XObject /Subtype /Image /Width 1 /Height 1 /ColorSpace /DeviceRGB /BitsPerComponent 8 /Length 3 >>\nstream\nABC\nendstream",
	}, append(extra, fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(cmap), cmap))...))
}

func readSearchText(t *testing.T, content string, unicode map[byte]string, catalog, page string, extra ...string) PDFTextPage {
	t.Helper()
	data := searchTextPDF(content, unicode, catalog, page, extra...)
	// The character map is the last object, numbered after the extra ones.
	data = []byte(strings.Replace(string(data), "/ToUnicode << /Length 0 >>", fmt.Sprintf("/ToUnicode %d 0 R", 7+len(extra)), 1))
	var got PDFTextPage
	require.NoError(t, ReadPDFTextPages(t.Context(), data, 0, 1, 1<<16, func(p PDFTextPage) (int, error) {
		got = p
		return 1 << 16, nil
	}))
	return got
}

func TestPDFSearchTextRepairs(t *testing.T) {
	// Arabic glyphs are drawn left to right, as PDFs store right-to-left lines.
	arabic := map[byte]string{'A': "0627", 'L': "06440627", 'M': "0645", 'N': "0646", 'Z': "0632",
		'Y': "06440645", 'W': "0627064406440647", 'P': "FEFB"}
	hyphen := map[byte]string{'~': "2010", '^': "0301"}
	spaced := func(word string, gap int) string {
		return "[(" + strings.Join(strings.Split(word, ""), fmt.Sprintf(") -%d (", gap)) + ")] TJ"
	}
	for _, tc := range []struct {
		name, content string
		unicode       map[byte]string
		want          string
	}{
		{"line-end U+2010", "(insur~) Tj 0 -16 Td (ance) Tj", hyphen, "insurance"},
		{"line-end U+2010 after an accent", "(esta^~) Tj 0 -16 Td (bamos) Tj", hyphen, "esta\u0301bamos"},
		{"U+2010 inside a line", "(co~op) Tj", hyphen, "co\u2010op"},
		{"U+2010 before a capital", "(Jean~) Tj 0 -16 Td (Paul) Tj", hyphen, "Jean\u2010\r\nPaul"},
		{"spaced heading", spaced("RECEIPT", 500), nil, "RECEIPT"},
		{"wider gap between words", "[(T) -300 (A) -300 (X) -900 (N) -300 (O) -300 (T) -300 (E)] TJ", nil, "TAX NOTE"},
		{"stored spaces", "(A B C D) Tj", nil, "A B C D"},
		{"table columns", "(A) Tj 60 0 Td (B) Tj 60 0 Td (C) Tj 60 0 Td (D) Tj", nil, "A B C D"},
		{"three spaced letters", spaced("ABC", 500), nil, "A B C"},
		{"uneven letters", "[(A) -200 (B) -700 (C) -200 (D) -700 (E)] TJ", nil, "A B C D E"},
		{"lam-alef", "(NZMLA) Tj", arabic, "\u0627\u0644\u0627\u0645\u0632\u0646"},
		{"lam-meem", "(NZYA) Tj", arabic, "\u0627\u0644\u0645\u0632\u0646"},
		{"presentation lam-alef", "(MPA) Tj", arabic, "\u0627\u0644\u0627\u0645"},
		{"four letters in one glyph", "(W) Tj", arabic, "\u0647\u0644\u0644\u0627"},
		{"ActualText keeps its order", "/Span << /ActualText <FEFF06270644> >> BDC (M) Tj EMC", arabic, "\u0627\u0644"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := readSearchText(t, "BT /F1 12 Tf 40 150 Td "+tc.content+" ET", tc.unicode, "", "")
			assert.Equal(t, tc.want, got.Text)
		})
	}
}

func TestPDFSearchTextFormValues(t *testing.T) {
	widget := func(field string, y int) string {
		return fmt.Sprintf("<< /Type /Annot /Subtype /Widget /Rect [100 %d 300 %d] /P 3 0 R %s >>", y, y+14, field)
	}
	fields := []string{
		widget("/FT /Tx /T (name) /V (Ada Example)", 100),
		widget("/FT /Ch /Ff 131072 /T (country) /Opt [[(nz) (New Zealand)] [(is) (Iceland)]] /V (is)", 80),
		widget("/FT /Tx /Ff 8192 /T (secret) /V (hunter2)", 60),
		widget("/FT /Tx /F 2 /T (hidden) /V (concealed)", 40),
		widget("/FT /Btn /T (box) /V /Yes /AS /Yes", 20),
		widget("/FT /Tx /T (flat) /V (Printed)", 130),
	}
	refs := "7 0 R 8 0 R 9 0 R 10 0 R 11 0 R 12 0 R"
	catalog, annots := "/AcroForm << /Fields ["+refs+"] >>", "/Annots ["+refs+"]"
	const label = "BT /F1 12 Tf 10 180 Td (Name) Tj ET BT /F1 12 Tf 105 133 Td (Printed) Tj ET"
	const scan = " q 600 0 0 200 0 0 cm /Scan Do Q"

	filled := readSearchText(t, label, nil, catalog, annots, fields...)
	assert.Equal(t, "Name\r\nPrinted\nAda Example\nIceland\n", filled.Text)

	damaged := strings.Replace(annots, "[", "[99 0 R (junk) << /Subtype /Widget /FT /Tx /V 5 >> ", 1)
	assert.Equal(t, filled.Text, readSearchText(t, label, nil, catalog, damaged, fields...).Text, "a damaged field must not cost the page")

	inside := readSearchText(t, "BT /F1 12 Tf 105 103 Td (99123 rosequartz) Tj ET", nil, "/AcroForm << /Fields [7 0 R 8 0 R] >>", "/Annots [7 0 R 8 0 R]",
		widget("/FT /Tx /T (number) /V (123)", 100), widget("/FT /Tx /T (word) /V (quartz)", 100))
	assert.Equal(t, "99123 rosequartz\n123\nquartz\n", inside.Text, "a search for whole words does not find a part of a longer one")

	marks := map[byte]string{'k': "0915", 'r': "0930", 's': "0936", 'i': "093F", 'a': "093E", 'q': "043A", '^': "0301"}
	marked := readSearchText(t, "BT /F1 12 Tf 105 103 Td (sikar q^) Tj ET", marks, "/AcroForm << /Fields [7 0 R 8 0 R] >>", "/Annots [7 0 R 8 0 R]",
		widget("/FT /Tx /T (after a mark) /V <FEFF0915093E0930>", 100), widget("/FT /Tx /T (before a mark) /V <FEFF043A>", 100))
	assert.Equal(t, "शिकार к\u0301\nकार\nк\n", marked.Text, "accents and vowel marks continue a word")

	bare := readSearchText(t, "", nil, catalog, annots, fields...)
	assert.Equal(t, "Ada Example\nIceland\nPrinted\n", bare.Text)
	assert.Positive(t, bare.Characters)

	scanned := readSearchText(t, scan, nil, catalog, annots, fields...)
	assert.Zero(t, scanned.Characters, "a scan under a form must still count as having no text")
	assert.Empty(t, scanned.Text)

	data := searchTextPDF(scan, nil, catalog, annots, fields...)
	require.NoError(t, ReadPDFTextPages(t.Context(), data, 0, 1, 4, func(PDFTextPage) (int, error) { return 4, nil }),
		"values that a scan leaves out must not count against the limit")
	_, pages, err := ScannedPDFPages(t.Context(), data, 1, 1)
	require.NoError(t, err)
	assert.Equal(t, []int{0}, pages, "form values must not skip OCR")
}
