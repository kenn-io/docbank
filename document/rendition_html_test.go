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
	var small strings.Builder
	for i := range 16 {
		fmt.Fprintf(&small, "<b a%d>", i)
	}
	small.WriteString(strings.Repeat("<p>x", 20))
	require.ErrorIs(t, checkHTMLTreeBudget(t.Context(), []byte(small.String()), 500), ErrRenditionXHTMLBudget)

	var full strings.Builder
	for i := range 480 {
		fmt.Fprintf(&full, "<b a%d>", i)
	}
	full.WriteString(strings.Repeat("<p>x", 600))
	_, err := RenditionMarkdownFromHTML(t.Context(), []byte(full.String()), false, 10_000)
	require.ErrorIs(t, err, ErrRenditionXHTMLBudget)
}

func TestWebHTMLKeepsOfficePrefixedTagsInline(t *testing.T) {
	t.Parallel()
	page := `<p>alpha<o:p></o:p> beta <st1:title>visible</st1:title> <v:object>kept</v:object></p>`
	got, err := RenditionMarkdownFromHTML(t.Context(), []byte(page), false, 10_000)
	require.NoError(t, err)
	require.Equal(t, "alpha beta visible kept", got)
}
