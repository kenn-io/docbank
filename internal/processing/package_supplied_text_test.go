package processing

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/querystore"
)

func TestPackageSuppliedTextPublishesExactVersionAndSearchableEvidence(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"pdf", "jpeg"} {
		t.Run(format, func(t *testing.T) {
			f := newPublicationFixture(t)
			versionID := f.versionID
			if format == "jpeg" {
				node := storeFile(t, f.catalog, f.blobs, "source.jpg", []byte("synthetic image bytes"), "image/jpeg")
				versionID = node.CurrentVersionID
			}
			source := mustVersion(t, f.catalog, versionID)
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
			require.Equal(t, querystore.SearchMatchContent, hits[0].Match)

			// The sender's text remains a separate immutable content version.
			separate := mustVersion(t, f.catalog, textVersion.ID)
			require.Equal(t, textNode.BlobHash, separate.BlobHash)
		})
	}
}

func TestPackageSuppliedTextNativeFamily(t *testing.T) {
	t.Parallel()
	for mediaType, want := range map[string]string{
		"message/rfc822": "mail", "application/zip": "text",
		"text/html": "text", "application/xhtml+xml": "text", "multipart/related": "text",
		"audio/mpeg": "audio", "video/mp4": "video", "image/x-custom": "image",
	} {
		family := suppliedTextNativeFormat(mediaType)
		require.Equal(t, want, family, mediaType)
	}
}
