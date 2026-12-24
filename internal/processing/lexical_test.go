package processing

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLexicalGenerationRebuildRemainsUnreachableUntilPublication(t *testing.T) {
	t.Parallel()
	// Mutation caught: rebuilding a generation must not flip the lexical head;
	// only the later atomic attachment/rendition/lexical publication may do so.
	fixture := newPublicationFixture(t)
	publisher := mustPublisher(t, fixture.catalog, fixture.blobs)
	first := mustPublishRendition(t, publisher, fixture.stage(t,
		publicationIDs{"b1", "51"}, "prior mercury evidence", "first markdown",
	))

	failingCatalog := &failAfterCatalogStage{renditionPublicationCatalog: fixture.catalog}
	failingPublisher := mustPublisher(t, failingCatalog, fixture.blobs)
	_, err := failingPublisher.PublishRendition(t.Context(), fixture.replacementStage(t,
		publicationIDs{"b2", "52"}, "replacement venus evidence", "second markdown",
	))
	require.ErrorIs(t, err, errInjectedPublication)

	rebuilt, err := RebuildLexicalGeneration(t.Context(), fixture.catalog, processingHash("92"))
	require.NoError(t, err)
	assert.Equal(t, processingHash("92"), rebuilt.ID)
	assert.Positive(t, rebuilt.SegmentCount)
	active, err := fixture.catalog.ActiveLexicalGeneration(t.Context())
	require.NoError(t, err)
	assert.Equal(t, first.LexicalGeneration, active)

	hits := mustSearchPage(t, fixture.catalog, "venus")
	assert.Empty(t, hits, "an unreachable generation cannot serve")
}
