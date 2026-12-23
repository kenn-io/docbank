package mcp

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/processing"
)

func TestListedTextRendition(t *testing.T) {
	f := newNativeExportFixture(t)
	server, _, _ := newProcessingDocumentServer(t, f)
	worker, err := processing.NewTextExtractWorker(f.catalog, f.blobs, nil)
	require.NoError(t, err)
	for _, tc := range []struct{ name, media, text string }{
		{"notes.txt", "text/plain", "Café hours"},
		{"notes.md", "text/markdown", "Café hours\n\n# Monday\nOpen at noon."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The extractor removes the BOM, so reading the original would give different offsets and a different checksum.
			hash, size, err := f.blobs.WriteContext(t.Context(), strings.NewReader("\ufeff"+tc.text))
			require.NoError(t, err)
			_, err = f.catalog.CreateFile(t.Context(), f.catalog.RootID(), tc.name, hash, size, tc.media)
			require.NoError(t, err)
			_, err = worker.ScanOnce(t.Context())
			require.NoError(t, err)
			_, err = f.catalog.MigrateLegacyPlainText(t.Context())
			require.NoError(t, err)

			page := exportCall(t, server, "list_documents", map[string]any{"path_prefix": "/" + tc.name})
			items := mustSliceValue(t, page["items"])
			require.Len(t, items, 1)
			doc := schemaMap(t, items[0])
			renditions := mustSliceValue(t, doc["active_renditions"])
			require.Len(t, renditions, 1)
			rend := schemaMap(t, renditions[0])
			out := exportCall(t, server, "read_rendition_text", map[string]any{
				"vault_id": f.catalog.VaultID(), "node_id": doc["node_id"],
				"content_version_id": doc["content_version_id"], "attachment_id": rend["attachment_id"],
			})
			require.Equal(t, tc.text, out["text"], out)
			require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(tc.text))), out["checksum"])
			citation := map[string]any{
				"version": 1, "vault_uid": f.catalog.VaultID(), "node_id": doc["node_id"],
				"content_version_id": doc["content_version_id"], "content_sha256": hash,
				"rendition_attachment_id": rend["attachment_id"], "build_id": rend["build_id"],
				"rendition_sha256": out["checksum"], "start": 0, "end": 4,
			}
			quote := exportCall(t, server, "resolve_text_citation", citation)
			require.Equal(t, "Café", quote["text"], quote)
			outline := exportCall(t, server, "get_text_outline", map[string]any{"citation": citation, "offset": 0})
			require.NotEmpty(t, outline["sections"], outline)
		})
	}
}
