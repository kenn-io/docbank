package pgschema_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/unicode/norm"

	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/pgtest"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/store/pgschema"
	"go.kenn.io/kit/search/textmatch/textmatchtest"
)

// An archive filled before migration 12 follows the matching rule afterward, in
// file names and content, with no reindex step.
func TestMatchTextUpgradeRecomputesStoredTextPostgres(t *testing.T) {
	t.Parallel()
	db, owner := pgtest.NewDatabase(t)
	ctx := t.Context()
	cfg := pgschema.Config{Schema: "documents", SchemaOwner: owner}
	asCurrent, asInstalled, err := pgschema.InstallVersion(ctx, db, cfg, 11)
	require.NoError(t, err)
	require.NoError(t, asCurrent())
	s, err := store.OpenPostgres(ctx, pgstoretest.RuntimeConfig(t, db, cfg), cfg, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	var named, bodies []int64
	create := func(name string) store.Node {
		digest := sha256.Sum256([]byte(name))
		node, err := s.CreateFile(ctx, s.RootID(), name, hex.EncodeToString(digest[:]), 1, "text/plain")
		require.NoError(t, err)
		return node
	}
	for i, example := range textmatchtest.Examples() {
		named = append(named, create(fmt.Sprintf("%03d %s", i, norm.NFC.String(example.Text))).ID)
		body := create(fmt.Sprintf("body-%03d.bin", i))
		require.NoError(t, s.RecordExtraction(ctx, store.ExtractionResult{BlobHash: body.BlobHash,
			Extractor: "synthetic", ExtractorVersion: 1, Status: store.ExtractionOK, Text: example.Text}))
		bodies = append(bodies, body.ID)
	}
	mine := create("мой отпуск.txt")
	// One rendition segment, without the build a published rendition needs.
	_, err = db.ExecContext(ctx, `ALTER TABLE documents.rendition_lexical_index DROP CONSTRAINT rendition_lexical_index_build_id_fkey`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO documents.rendition_lexical_index(row_id,build_id,segment_id,text,search_text)
		VALUES(1,'synthetic','\x01',convert_to('мой отпуск','UTF8'),'мой отпуск')`)
	require.NoError(t, err)
	segmentHas := func(word string) (has bool) {
		require.NoError(t, db.QueryRowContext(ctx, `SELECT search_vector @@ plainto_tsquery('simple',$1)
			FROM documents.rendition_lexical_index WHERE row_id=1`, word).Scan(&has))
		return has
	}
	require.NoError(t, asInstalled())
	found := func(query string) []int64 {
		hits, _, err := s.SearchPage(ctx, query, 1000)
		require.NoError(t, err)
		ids := make([]int64, len(hits))
		for i, hit := range hits {
			ids[i] = hit.Node.ID
		}
		return ids
	}
	require.Contains(t, found("мои"), mine.ID, "version 11 takes й for и")
	require.True(t, segmentHas("мои"), "version 11 indexes rendition text the same way")

	_, err = pgschema.Setup(ctx, db, cfg)
	require.NoError(t, err)
	assert.NotContains(t, found("мои"), mine.ID)
	assert.Contains(t, found("мой"), mine.ID)
	assert.False(t, segmentHas("мои"), "rendition text is recomputed")
	assert.True(t, segmentHas("мой"))
	for i, example := range textmatchtest.Examples() {
		// Word search matches from the start of a word and ignores punctuation.
		switch norm.NFC.String(example.Query) + " " + norm.NFC.String(example.Text) {
		case "s Maß", "й Зайка", "! ！", "小龙 李小龙":
			continue
		}
		hits := found(example.Query)
		assert.Equal(t, example.Match, slices.Contains(hits, named[i]), "file name: %+q in %+q", example.Query, example.Text)
		assert.Equal(t, example.Match, slices.Contains(hits, bodies[i]), "content: %+q in %+q", example.Query, example.Text)
	}
}
