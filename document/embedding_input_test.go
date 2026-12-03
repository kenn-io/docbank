package document

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// This test verifies rendered length matches the encoded template output.
func TestModelInputRenderedLength(t *testing.T) {
	t.Parallel()
	contract, err := NewModelInputContract(ModelInputContractConfig{Profile: ModelInputProfileCustom, CompatibilityID: "test-space", Document: ModelInputEncoder{Mode: ModelInputModeText, Template: strings.Repeat("x", 4096-len("{{content}}")) + "{{content}}"}, Query: ModelInputEncoder{Mode: ModelInputModeText, Template: "{{content}}"}})
	require.NoError(t, err)
	content := strings.Repeat("y", 1<<20)
	length, err := modelInputRenderedLength(contract.Document, content)
	require.NoError(t, err)
	assert.Equal(t, int64((1<<20)+4096-len("{{content}}")), length)
}

func BenchmarkModelInputRenderedLength(b *testing.B) {
	contract, err := NewModelInputContract(ModelInputContractConfig{Profile: ModelInputProfileCustom, CompatibilityID: "test-space", Document: ModelInputEncoder{Mode: ModelInputModeText, Template: strings.Repeat("x", 4096-len("{{content}}")) + "{{content}}"}, Query: ModelInputEncoder{Mode: ModelInputModeText, Template: "{{content}}"}})
	require.NoError(b, err)
	content := strings.Repeat("y", 1<<20)
	want := int64((1 << 20) + 4096 - len("{{content}}"))
	b.ReportAllocs()
	for b.Loop() {
		length, err := modelInputRenderedLength(contract.Document, content)
		if err != nil || length != want {
			b.Fatalf("modelInputRenderedLength() = (%d, %v), want (%d, nil)", length, err, want)
		}
	}
}
