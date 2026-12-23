package processing

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/loadfile"
	"go.kenn.io/docbank/internal/store"
)

func TestPackageSuppliedTextPublishesExactVersionAndSearchableEvidence(t *testing.T) {
	t.Parallel()
	// Omitting rendition publication, binding the text as the source, or
	// indexing another version must make this end-to-end assertion fail.
	f := newPublicationFixture(t)
	source := mustVersion(t, f.catalog, f.versionID)
	textBytes := []byte("quenchwood sender text")
	textNode := storeFile(t, f.catalog, f.blobs, "sender.txt", textBytes, "text/plain")
	textVersion := mustVersion(t, f.catalog, textNode.CurrentVersionID)

	generationID, err := PublishPackageSuppliedText(t.Context(), f.catalog, f.blobs,
		uuid.NewString(), "row-1", source, textVersion, "utf-8")
	require.NoError(t, err)
	require.NotEmpty(t, generationID)
	active, err := f.catalog.ActiveLexicalGeneration(t.Context())
	require.NoError(t, err)
	require.Equal(t, generationID, active.ID)
	hits := mustSearchPage(t, f.catalog, "quenchwood")
	require.Len(t, hits, 1)
	require.Equal(t, source.ID, hits[0].Node.CurrentVersionID)
	require.Equal(t, store.SearchMatchContent, hits[0].Match)

	// The sender's text remains a separate immutable content version.
	separate := mustVersion(t, f.catalog, textVersion.ID)
	require.Equal(t, textNode.BlobHash, separate.BlobHash)
}

func TestPackageSuppliedTextIndexesTextForUnsupportedNative(t *testing.T) {
	t.Parallel()
	// Accepting a native format the provider does not declare would attach a
	// searchable rendition without a valid provider capability.
	f := newPublicationFixture(t)
	node := storeFile(t, f.catalog, f.blobs, "source.jpg", []byte("synthetic image bytes"), "image/jpeg")
	source := mustVersion(t, f.catalog, node.CurrentVersionID)
	_, err := PublishPackageSuppliedText(t.Context(), f.catalog, f.blobs,
		uuid.NewString(), "row-2", source, source, "utf-8")
	require.ErrorContains(t, err, "unsupported native media type")
	textNode := storeFile(t, f.catalog, f.blobs, "sender.txt", []byte("unicorn text"), "text/plain")
	textVersion := mustVersion(t, f.catalog, textNode.CurrentVersionID)
	_, err = PublishPackageSuppliedText(t.Context(), f.catalog, f.blobs,
		uuid.NewString(), "row-2", source, textVersion, "utf-8")
	require.NoError(t, err)
	hits := mustSearchPage(t, f.catalog, "unicorn")
	require.Len(t, hits, 1)
	require.Equal(t, textVersion.ID, hits[0].Node.CurrentVersionID)
}

func TestPackageImportIndexesTextSeparatelyForSpreadsheet(t *testing.T) {
	t.Parallel()
	f := newPublicationFixture(t)
	add := func(name, mediaType, body string) string {
		return storeFile(t, f.catalog, f.blobs, name, []byte(body), mediaType).CurrentVersionID
	}
	original := add("data.xls", "application/vnd.ms-excel", "synthetic sheet")
	supplied := add("data.txt", "text/plain", "quenchwood")
	member := store.CollectionSnapshotMember{ContentVersionID: original, Representations: []store.CollectionSnapshotRepresentation{{Role: "supplied_text", Status: packageStateAvailable, ContentVersionID: supplied}}}
	worker := PackageImportWorker{cfg: PackageImportConfig{Catalog: f.catalog, Blobs: f.blobs, Mutate: func(_ context.Context, fn func() error) error { return fn() }}}
	record := loadfile.Record{Files: []loadfile.FileRef{{RelPath: "data.txt"}}}
	gaps, err := worker.indexPackageSuppliedText(t.Context(), uuid.NewString(), "row-1", "utf-8", record, &member)
	require.NoError(t, err)
	require.Empty(t, gaps)
	require.Equal(t, original, member.ContentVersionID)
	hits := mustSearchPage(t, f.catalog, "quenchwood")
	require.Len(t, hits, 1)
	require.Equal(t, supplied, hits[0].Node.CurrentVersionID)
}
