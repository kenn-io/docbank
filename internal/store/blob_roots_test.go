package store

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
)

func TestEveryBlobReferenceLeadsAnIndex(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	rows, err := s.DB.QueryContext(t.Context(), `
		SELECT tables.name || '.' || fk."from"
		FROM pragma_table_list() AS tables, pragma_foreign_key_list(tables.name) AS fk
		WHERE tables.schema = 'main' AND fk."table" = 'blobs'
		AND NOT EXISTS (
			SELECT 1 FROM pragma_index_list(tables.name) AS indexes,
			pragma_index_info(indexes.name) AS columns
			WHERE columns.seqno = 0 AND columns.name = fk."from"
		)
		ORDER BY tables.name, fk."from"`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var missing []string
	for rows.Next() {
		var column string
		require.NoError(t, rows.Scan(&column))
		missing = append(missing, column)
	}
	require.NoError(t, rows.Err())
	assert.Empty(t, missing, "blob references need a leading index for GC deletes")
}

// Every consumer of blob reachability must agree on one rule: GC candidates,
// the derivative purge inventory, version-prune reference counts, and backup
// capture all read BlobRootReferences. This fixture holds one blob per root
// kind, one blob per GC hold, and one orphan, and checks each consumer against
// the same answer.
func TestBlobReachabilityRuleAgreesAcrossConsumers(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	ctx := t.Context()
	build := catalogRenditionBuild(s, catalogProcessingProfile(t, false))
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	previewOutput := fakeHash("71")
	_, err := s.PublishVisualPreview(ctx, versions[0],
		readyVisualPreview(t, catalogSourceHash, previewOutput, 9),
		&corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	staged, orphan, purgePending := fakeHash("72"), fakeHash("73"), fakeHash("74")
	require.NoError(t, s.RecordRenditionBlob(ctx, staged, 5,
		corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 5, Created: true}))
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := s.EnsureBlobTx(t.Context(), tx, orphan, 3); err != nil {
			return err
		}
		if err := s.EnsureBlobTx(t.Context(), tx, purgePending, 4); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), `INSERT INTO derivative_blob_purge_pending(blob_hash) VALUES(?)`, purgePending)
		return err
	}))

	unreachable, err := s.UnreachableBlobs(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{orphan}, blobHashes(unreachable),
		"only the orphan is collectible; roots and holds keep every other blob")
	page, err := s.UnreachableBlobsPageFrom(ctx, nil, 100)
	require.NoError(t, err)
	pageHashes := make([]string, 0, len(page.Items))
	for _, candidate := range page.Items {
		pageHashes = append(pageHashes, candidate.Hash)
	}
	assert.Equal(t, []string{orphan}, pageHashes)

	references := make(map[string]int)
	rows, err := s.DB.QueryContext(ctx, `SELECT blob_hash, COUNT(*) FROM (
		`+corestore.BlobReferenceRowsSQL(corestore.BlobRootReferences)+`
		) GROUP BY blob_hash`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	for rows.Next() {
		var hash string
		var count int
		require.NoError(t, rows.Scan(&hash, &count))
		references[hash] = count
	}
	require.NoError(t, rows.Err())
	for _, rooted := range []string{
		catalogSourceHash, catalogEvidenceBlobHash, catalogMarkdownBlobHash, previewOutput,
	} {
		assert.Positive(t, references[rooted], "%s must count as referenced", rooted)
	}
	for _, unrooted := range []string{staged, orphan, purgePending} {
		assert.Zero(t, references[unrooted], "%s must not count as referenced", unrooted)
	}

	authorized := make(map[string]struct{})
	authorizedRows, err := s.DB.QueryContext(ctx, corestore.BackupBlobAuthorityCTE()+
		`SELECT hash FROM backup_authorized_blobs`)
	require.NoError(t, err)
	defer func() { require.NoError(t, authorizedRows.Close()) }()
	for authorizedRows.Next() {
		var hash string
		require.NoError(t, authorizedRows.Scan(&hash))
		authorized[hash] = struct{}{}
	}
	require.NoError(t, authorizedRows.Err())
	expected := make(map[string]struct{}, len(references))
	for hash := range references {
		expected[hash] = struct{}{}
	}
	assert.Equal(t, expected, authorized)
	for _, excluded := range []string{staged, orphan, purgePending} {
		assert.NotContains(t, authorized, excluded, "%s must not enter backup authority", excluded)
	}

	purgeTargets, err := s.UnreachableDerivativePurgeBlobs(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{purgePending}, blobHashes(purgeTargets))

	mustExec(t, s.DB, `DELETE FROM rendition_blob_staging WHERE blob_hash=?`, staged)
	unreachable, err = s.UnreachableBlobs(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{staged, orphan}, blobHashes(unreachable),
		"staged bytes become collectible once no manifest claims them")
}

func blobHashes(blobs []auditstore.BlobInfo) []string {
	hashes := make([]string, 0, len(blobs))
	for _, blob := range blobs {
		hashes = append(hashes, blob.Hash)
	}
	return hashes
}
