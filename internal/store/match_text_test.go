package store_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestUpgradeFromSchemaV53FoldsExistingText(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "docbank.db")
			db, legacy := newReleasedFixtureStore(t, path, driver.Driver, schemaNightlyV53SQL, 53)
			// The released index finds neither of these by its plain spelling.
			named := createReleasedFixtureFile(t, legacy, "Straße.txt", storetest.TestSHA256([]byte("named")), 1, "text/plain")
			body := createReleasedFixtureFile(t, legacy, "body.bin", storetest.TestSHA256([]byte("body")), 1, "text/plain")
			storetest.MustExec(t, db, `INSERT INTO extracted_text(blob_hash,extractor,extractor_version,status,attempts,text,extracted_at)
				VALUES(?,?,?,'ok',1,'ОТЧЁТ',?)`, body.BlobHash, processingstore.LegacyPlainTextExtractor, processingstore.LegacyPlainTextExtractorVersion,
				corestore.NowRFC3339())
			storetest.MustExec(t, db, `INSERT INTO content_fts(rowid,blob_hash,extractor,text)
				SELECT rowid,blob_hash,extractor,text FROM extracted_text WHERE blob_hash=?`, body.BlobHash)
			require.NoError(t, db.Close())

			s, err := store.Open(t.Context(), path, driver.Driver)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			for query, want := range map[string]int64{"strasse": named.ID, "отчет": body.ID} {
				hits, _, err := s.SearchPage(t.Context(), query, 10)
				require.NoError(t, err)
				require.Len(t, hits, 1, query)
				assert.Equal(t, want, hits[0].Node.ID, query)
			}
		})
	}
}
