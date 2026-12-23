package processing

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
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

func TestPackageSuppliedTextIndexesJPEGNative(t *testing.T) {
	t.Parallel()
	f := newPublicationFixture(t)
	node := storeFile(t, f.catalog, f.blobs, "source.jpg", []byte("synthetic image bytes"), "image/jpeg")
	source := mustVersion(t, f.catalog, node.CurrentVersionID)
	textNode := storeFile(t, f.catalog, f.blobs, "sender.txt", []byte("unicorn text"), "text/plain")
	textVersion := mustVersion(t, f.catalog, textNode.CurrentVersionID)
	_, err := PublishPackageSuppliedText(t.Context(), f.catalog, f.blobs,
		uuid.NewString(), "row-2", source, textVersion, "utf-8")
	require.NoError(t, err)
	hits := mustSearchPage(t, f.catalog, "unicorn")
	require.Len(t, hits, 1)
	require.Equal(t, source.ID, hits[0].Node.CurrentVersionID)
}

func TestPackageSuppliedTextNativeFamily(t *testing.T) {
	for mediaType, want := range map[string]string{
		"application/pdf": "pdf", "image/tiff": "image", "text/plain": "text", "application/json": "structured",
		"image/jpeg": "image", "application/msword": "word", "text/csv": "spreadsheet", "message/rfc822": "mail", "application/zip": "text", "application/octet-stream": "text",
		"audio/mpeg": "audio", "video/mp4": "video", "image/x-custom": "image",
	} {
		family := suppliedTextNativeFormat(mediaType)
		require.Equal(t, want, family, mediaType)
	}
}
