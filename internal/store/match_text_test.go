package store_test

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestUpgradeFoldsExistingText(t *testing.T) {
	t.Parallel()
	for _, version := range []int{52, 53} {
		for _, driver := range storetest.V090UpgradeDrivers() {
			for _, converted := range []bool{false, true} {
				t.Run(fmt.Sprintf("v%d/%s/converted=%t", version, driver.Name, converted), func(t *testing.T) {
					ctx := t.Context()
					path := filepath.Join(t.TempDir(), "docbank.db")
					db, legacy := newReleasedFixtureStore(t, path, driver.Driver, releasedSchemaFixtures[version], version)
					kind, err := store.ClassifyDatabaseSchema(ctx, driver.Driver, db, "")
					require.NoError(t, err)
					require.NotNil(t, kind.Source.InPlaceStatements())
					named := createReleasedFixtureFile(t, legacy, "Straße.txt", storetest.TestSHA256([]byte("named")), 1, "text/plain")
					body := createReleasedFixtureFile(t, legacy, "body.bin", storetest.TestSHA256([]byte("body")), 1, "text/plain")
					storetest.MustExec(t, db, `INSERT INTO extracted_text(blob_hash,extractor,extractor_version,status,attempts,text,extracted_at)
						VALUES(?,?,?,'ok',1,'ОТЧЁТ',?)`, body.BlobHash, processingstore.LegacyPlainTextExtractor, processingstore.LegacyPlainTextExtractorVersion,
						corestore.NowRFC3339())
					if converted {
						// The current converter clears content_index instead of the old content_fts.
						storetest.MustExec(t, db, `CREATE TEMP TABLE content_index(row_id INTEGER PRIMARY KEY)`)
						report, err := legacy.MigrateLegacyPlainText(ctx)
						require.NoError(t, err)
						require.Equal(t, 1, report.MigratedBuilds)
					} else {
						storetest.MustExec(t, db, `INSERT INTO content_fts(rowid,blob_hash,extractor,text)
							SELECT rowid,blob_hash,extractor,text FROM extracted_text WHERE blob_hash=?`, body.BlobHash)
					}
					storetest.MustExec(t, db, `INSERT INTO photo_metadata_fts(generation_id,text) VALUES('camera','Weiß')`)
					storetest.MustExec(t, db, `INSERT INTO photo_authored_fts(rowid,caption) VALUES(17,'Grüße')`)
					storetest.MustExec(t, db, `INSERT INTO photo_suggestion_fts(rowid,caption) VALUES(23,'Fluß')`)
					storetest.MustExec(t, db, `INSERT INTO tag_fts(name,tag_id) VALUES('Fuß','tag')`)
					require.NoError(t, db.Close())

					s, err := store.OpenWithOptions(ctx, path, store.OpenOptions{Driver: driver.Driver, DeferBackgroundMaintenance: true})
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, s.Close()) })
					var count int
					if converted {
						require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT count(*) FROM content_index").Scan(&count))
						assert.Zero(t, count)
						pending, err := s.LegacyPlainTextPending(ctx)
						require.NoError(t, err)
						assert.False(t, pending)
					} else {
						var bodyText string
						require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT text FROM content_index WHERE blob_hash=?", body.BlobHash).Scan(&bodyText))
						assert.Equal(t, "ОТЧЁТ", bodyText)
					}
					for query, want := range map[string]int64{"strasse": named.ID, "отчет": body.ID} {
						hits, _, err := s.SearchPage(ctx, query, 10)
						require.NoError(t, err)
						require.Len(t, hits, 1, query)
						assert.Equal(t, want, hits[0].Node.ID, query)
					}
					for _, query := range []string{
						`SELECT count(*) FROM photo_metadata_fts WHERE photo_metadata_fts MATCH 'weiss' AND generation_id='camera'`,
						`SELECT count(*) FROM photo_authored_fts WHERE photo_authored_fts MATCH 'grusse' AND rowid=17`,
						`SELECT count(*) FROM photo_suggestion_fts WHERE photo_suggestion_fts MATCH 'fluss' AND rowid=23`,
						`SELECT count(*) FROM tag_fts WHERE tag_fts MATCH 'fuss' AND tag_id='tag'`,
					} {
						require.NoError(t, s.DB.QueryRowContext(ctx, query).Scan(&count))
						assert.Equal(t, 1, count, query)
					}
					_, _, err = s.Move(ctx, named.ID, s.RootID(), "renamed.txt", -1)
					require.NoError(t, err)
					require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM nodes_fts WHERE nodes_fts MATCH 'strasse'`).Scan(&count))
					assert.Zero(t, count)
				})
			}
		}
	}
}
