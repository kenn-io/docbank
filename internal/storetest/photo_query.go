package storetest

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

func BrowsePhotoNode(t *testing.T, s *store.Store, name, hash, mime string) corestore.Node {
	t.Helper()
	node := MustFile(t, s, s.RootID(), name, hash, 20, mime)
	return node
}

func BrowsePhotoMetadata(t *testing.T, s *store.Store, node corestore.Node, fingerprint string, fields ...document.SourceMetadataFieldV1) {
	t.Helper()
	MustPublishMetadata(t, s, node.BlobHash, BrowseHash(fingerprint), PhotoCanonical(t, fields...))
}

func BrowsePhotoPage(t *testing.T, s *store.Store, raw string) photostore.PhotoBrowsePage {
	t.Helper()
	page := MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: SnapshotTestQuery(t, raw)}, nil)
	return page
}

func BrowseHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func MustPhotoCompiled(t *testing.T, s *store.Store, value query.Query) photostore.CompiledQuery {
	t.Helper()
	compiled, err := (querystore.QueryCompiler{PhotoDisplayMetadata: true}).Compile(t.Context(), value, querystore.QueryResolver{Q: s.DB, Postgres: s.PostgresSchema != ""})
	require.NoError(t, err)
	return compiled
}

func IngestMtimePhoto(t *testing.T, s *store.Store, run photostore.IngestRun, name, mtime string) corestore.Node {
	t.Helper()
	node := MustIngestExact(t, s, run, s.RootID(), name, BrowseHash(name), 20, "image/jpeg", "/shots/"+name, mtime)
	return node
}

func EXIFCapture(stamp string) document.SourceMetadataFieldV1 {
	return PhotoMetadataField("created", "image.exif", "DateTimeOriginal",
		PhotoTimestamp(stamp, stamp, document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneUTC, ""))
}
