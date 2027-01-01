package document

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/html"
)

func TestWebHTMLTreeBudget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		page  string
		limit int
	}{
		{"<p class=block hidden>abc</p>", 5},
		{"<b hidden>abc</b>", 3*7 + 1},
	} {
		_, err := webHTMLForParsing(t.Context(), []byte(tc.page), tc.limit)
		require.NoError(t, err)
		_, err = webHTMLForParsing(t.Context(), []byte(tc.page), tc.limit-1)
		require.ErrorIs(t, err, ErrRenditionXHTMLBudget)
	}
}

func TestWebHTMLBoundsFormattingCopies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, open, tag, close string
		factor                 int
	}{
		{"plain", "<p>", "<b a%d>", "", 1},
		{"self closing", "<p>", "<b a%d />", "", 1},
		{"foreign style", "<svg><style>", "<b a%d>", "</style></svg>", 1},
		{"table cell", "", "<b a%d><table><tbody><tr><td></b></td></tr></tbody></table>", "", 1},
		{"hidden", "<p>", "<b hidden a%d>", "", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var page strings.Builder
			page.WriteString(tc.open)
			for i := range 16 {
				fmt.Fprintf(&page, tc.tag, i)
			}
			page.WriteString(tc.close)
			page.WriteString(strings.Repeat("<p>x", 20))
			z := html.NewTokenizer(strings.NewReader(page.String()))
			tokens := 0
			for z.Next() != html.ErrorToken {
				tokens++
			}
			data, err := webHTMLForParsing(t.Context(), []byte(page.String()), 1000)
			require.NoError(t, err)
			root, err := html.Parse(bytes.NewReader(data))
			require.NoError(t, err)
			nodes := 0
			for range root.Descendants() {
				nodes++
			}
			require.LessOrEqual(t, nodes, tokens*tc.factor+3)
		})
	}
}

func TestWebHTMLKeepsOfficePrefixedTagsInline(t *testing.T) {
	t.Parallel()
	page := `<p>alpha<o:p></o:p> beta <st1:title>visible</st1:title> <v:object>kept</v:object></p>`
	got, err := RenditionMarkdownFromHTML(t.Context(), []byte(page), false, 10_000)
	require.NoError(t, err)
	require.Equal(t, "alpha beta visible kept", got)
}

func TestWebHTMLPreservesRawText(t *testing.T) {
	t.Parallel()
	const literal = "<b>one & two</b> &amp;"
	for _, page := range []string{"<xmp>" + literal + "</xmp>", "<plaintext>" + literal} {
		got, err := RenditionMarkdownFromHTML(t.Context(), []byte(page), false, 1000)
		require.NoError(t, err)
		require.Contains(t, got, literal)
	}
}

func TestWebHTMLMisnestedFormatting(t *testing.T) {
	t.Parallel()
	page := strings.Repeat("<b><p>clause</b></p>", 513)
	got, err := RenditionMarkdownFromHTML(t.Context(), []byte(page), false, 10000)
	require.NoError(t, err)
	require.Equal(t, 513, strings.Count(got, "clause"))
}

func TestWebHTMLSelfClosingSVG(t *testing.T) {
	t.Parallel()
	for _, tag := range []string{"title", "style", "script"} {
		page := []byte("banner<svg><" + tag + "/></svg><p>orchard</p>")
		_, err := webHTMLForParsing(t.Context(), page, 6)
		require.ErrorIs(t, err, ErrRenditionXHTMLBudget)
		got, err := RenditionMarkdownFromHTML(t.Context(), page, false, 100)
		require.NoError(t, err)
		require.Equal(t, "banner\n\norchard", got)
	}
}

func TestWebHTMLWhitespaceAllocationBudget(t *testing.T) {
	t.Parallel()
	const budget = 2048
	writer := renditionHTMLWriter{work: &renditionXHTMLWork{remaining: budget}}
	writer.writeWebText(strings.Repeat("a \t", 100))
	writer.writeWebText("  last")
	text, err := writer.boundedMarkdown(budget, 204)
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("a ", 100)+"last", text)
}

func TestWebHTMLSeparatesTextAfterBlocks(t *testing.T) {
	t.Parallel()
	const page = "<html><body><address>Contact</address>Details<table><tr><td><h2>Title</h2>Notes<ul><li>Item</li></ul>Price</td></tr></table></body></html>"
	for _, xhtml := range []bool{false, true} {
		text, err := RenditionMarkdownFromHTML(t.Context(), []byte(page), xhtml, 1000)
		require.NoError(t, err)
		require.Contains(t, text, "Contact\n\nDetails")
		require.Contains(t, text, "Title Notes Item Price")
	}
}
