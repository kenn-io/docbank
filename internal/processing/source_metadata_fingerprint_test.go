package processing

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSourceMetadataExtractorFingerprintIncludesEmailRecipe(t *testing.T) {
	t.Parallel()
	recipe := sourceMetadataEmailRecipe()
	current := fingerprintSourceMetadataExtractor(sourceMetadataExtractorDescriptor, recipe)
	assert.Equal(t, SourceMetadataImplementationID, sourceMetadataImplementationID(sourceMetadataExtractorDescriptor, recipe))
	assert.Equal(t, current, SourceMetadataExtractorFingerprint)
	recipe.GoVersion += "-different"
	assert.NotEqual(t, current, fingerprintSourceMetadataExtractor(sourceMetadataExtractorDescriptor, recipe))
}
