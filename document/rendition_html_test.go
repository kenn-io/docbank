package document

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWebHTMLTreeBudget(t *testing.T) {
	t.Parallel()
	const page = `<p class="block" hidden>abc</p>`
	// Opening tag, two attributes, text and closing tag.
	require.NoError(t, checkHTMLTreeBudget(t.Context(), []byte(page), 5))
	require.ErrorIs(t, checkHTMLTreeBudget(t.Context(), []byte(page), 4), ErrRenditionXHTMLBudget)
}

func TestWebHTMLRejectsActiveFormattingAmplification(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	for i := range 480 {
		fmt.Fprintf(&b, "<b a%d>", i)
	}
	for range 1000 {
		b.WriteString("<p>x")
	}
	_, err := RenditionMarkdownFromHTML(t.Context(), []byte(b.String()), false, 10_000)
	require.ErrorIs(t, err, ErrRenditionXHTMLBudget)
}

func TestWebHTMLKeepsOfficePrefixedTagsInline(t *testing.T) {
	t.Parallel()
	page := `<p>alpha<o:p></o:p> beta <st1:title>visible</st1:title> <v:object>kept</v:object></p>`
	got, err := RenditionMarkdownFromHTML(t.Context(), []byte(page), false, 10_000)
	require.NoError(t, err)
	require.Equal(t, "alpha beta visible kept", got)
}
