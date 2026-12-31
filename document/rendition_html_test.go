package document

import (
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
