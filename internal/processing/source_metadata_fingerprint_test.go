package processing

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/docbank/internal/emailmime"
)

func TestSourceMetadataExtractorFingerprintIncludesEmailRecipe(t *testing.T) {
	t.Parallel()
	recipe := sourceMetadataEmailRecipe()
	current := fingerprintSourceMetadataExtractor(sourceMetadataExtractorDescriptor, recipe)
	assert.Equal(t, current, SourceMetadataExtractorFingerprint)
	recipe.GoVersion += "-different"
	assert.NotEqual(t, current, fingerprintSourceMetadataExtractor(sourceMetadataExtractorDescriptor, recipe))
}

func TestEmailSearchRevisionPreservesSourceMetadataIdentity(t *testing.T) {
	t.Parallel()
	old := emailmime.Recipe()
	old.ImplementationRevision = 4
	assert.Equal(t, fingerprintSourceMetadataExtractor(sourceMetadataExtractorDescriptor, old), SourceMetadataExtractorFingerprint)
	assert.Equal(t, sourceMetadataImplementationID(sourceMetadataExtractorDescriptor, old), SourceMetadataImplementationID)
}
