//go:build screenshots

package pdfstamp

import (
	"bytes"
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFixturePDF(t *testing.T) {
	fixtureMetadata = assembleFixturePDF
	defer func() { fixtureMetadata = nil }()
	labels := []PageLabel{{3, "OUR000041"}, {6, "OUR000042"}}
	source := syntheticNumberedPDF(t)
	makePDF := func() []byte {
		var stamped, merged bytes.Buffer
		_, err := StampSelected(t.Context(), bytes.NewReader(source), labels, validRecipe(t), &stamped)
		require.NoError(t, err)
		_, err = CombineStamped(t.Context(), [][]byte{stamped.Bytes()}, labels, &merged)
		require.NoError(t, err)
		return merged.Bytes()
	}
	require.Equal(t, sha256.Sum256(makePDF()), sha256.Sum256(makePDF()))
}
