package peoplestore_test

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkTextPublicationPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	for name, text := range map[string]string{"unicode": "Résumé 日本語\n\tExact spacing.\n", "empty": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := storetest.NewPostgresQueryStore(t)
			ctx := t.Context()
			node, err := s.CreateFile(ctx, s.RootID(), "notes.txt", storetest.TestSHA256([]byte(text)), int64(len(text)), "text/plain")
			require.NoError(t, err)
			require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: node.BlobHash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionFailed, Error: "synthetic first attempt"}))
			initial, err := s.MigrateLegacyPlainText(ctx)
			require.NoError(t, err)
			pending, err := s.PendingTextExtractions(ctx, 10)
			require.NoError(t, err)
			require.Equal(t, []peoplestore.ExtractionCandidate{{BlobHash: node.BlobHash, Size: node.Size}}, pending)
			result := peoplestore.ExtractionResult{BlobHash: node.BlobHash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: text}
			require.NoError(t, s.RecordExtraction(ctx, result))
			first, err := s.ActiveRendition(ctx, node.CurrentVersionID, initial.ProfileFingerprint)
			require.NoError(t, err)
			require.Len(t, first.Build.LexicalSegments, 1)
			require.Equal(t, text, first.Build.LexicalSegments[0].Text)
			var indexed string
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT text FROM rendition_lexical_index WHERE build_id=$1`, first.Build.ID).Scan(&indexed))
			require.Equal(t, text, indexed)
			second, err := s.CreateFile(ctx, s.RootID(), "copy.txt", node.BlobHash, node.Size, "text/plain")
			require.NoError(t, err)
			_, cursor, err := s.VaultChanges(ctx, "", 100)
			require.NoError(t, err)
			require.NoError(t, s.RecordExtraction(ctx, result))
			replayed, err := s.ActiveRendition(ctx, node.CurrentVersionID, initial.ProfileFingerprint)
			require.NoError(t, err)
			require.Equal(t, first.Build, replayed.Build, "re-extraction must keep the immutable build")
			require.Equal(t, first.Attachment, replayed.Attachment, "re-extraction must keep the immutable attachment")
			copied, err := s.ActiveRendition(ctx, second.CurrentVersionID, initial.ProfileFingerprint)
			require.NoError(t, err)
			require.Equal(t, first.Build, copied.Build)
			changes, _, err := s.VaultChanges(ctx, cursor, 100)
			require.NoError(t, err)
			require.Len(t, changes, 1)
			require.Equal(t, second.ID, changes[0].NodeID)
			require.Equal(t, "processed", changes[0].Kind)
			pending, err = s.PendingTextExtractions(ctx, 10)
			require.NoError(t, err)
			require.Empty(t, pending)
			storetest.CheckRetentionMetadata(t, s)
		})
	}
}

func checkTextPublicationRollbackPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	s := storetest.OpenPostgresStore(t, owner, login)
	oldHash := storetest.FakeHash("81")
	storetest.MustFile(t, s, s.RootID(), "published.txt", oldHash, 32, "text/plain")
	storetest.SeedCachedPlainText(t, s, oldHash, "already published")
	initial, err := s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	node, err := s.CreateFile(ctx, s.RootID(), "waiting.txt", storetest.FakeHash("82"), 12, "text/plain")
	require.NoError(t, err)
	_, cursor, err := s.VaultChanges(ctx, "", 100)
	require.NoError(t, err)
	var role string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
	_, err = setup.ExecContext(ctx, "REVOKE INSERT ON documents.rendition_heads FROM "+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)
	result := peoplestore.ExtractionResult{BlobHash: node.BlobHash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "ready text"}
	err = s.RecordExtraction(ctx, result)
	require.ErrorContains(t, err, "publishing legacy extraction authority transition")
	require.ErrorContains(t, err, "permission denied for table rendition_heads")
	var cached int
	var generation string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM extracted_text WHERE blob_hash=$1`, node.BlobHash).Scan(&cached))
	require.Zero(t, cached, "failed publication must roll back the extracted-text cache too")
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT generation_id FROM rendition_lexical_heads WHERE singleton=1`).Scan(&generation))
	require.Equal(t, initial.LexicalGenerationID, generation)
	var builds int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM rendition_builds WHERE source_sha256<>$1`, oldHash).Scan(&builds))
	require.Zero(t, builds, "failed publication must not retain its new immutable build")
	pending, err := s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, []peoplestore.ExtractionCandidate{{BlobHash: node.BlobHash, Size: node.Size}}, pending)
	changes, _, err := s.VaultChanges(ctx, cursor, 100)
	require.NoError(t, err)
	require.Empty(t, changes)
	_, err = setup.ExecContext(ctx, "GRANT INSERT ON documents.rendition_heads TO "+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, result))
	view, err := s.ActiveRendition(ctx, node.CurrentVersionID, initial.ProfileFingerprint)
	require.NoError(t, err)
	require.Len(t, view.Build.LexicalSegments, 1)
	require.Equal(t, result.Text, view.Build.LexicalSegments[0].Text)
	pending, err = s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, pending)
	storetest.CheckRetentionMetadata(t, s)
}

func checkTextPurgeScopesPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	first, err := s.CreateFile(ctx, s.RootID(), "first.txt", storetest.FakeHash("83"), 11, "text/plain")
	require.NoError(t, err)
	second, err := s.CreateFile(ctx, s.RootID(), "second.txt", first.BlobHash, first.Size, "text/plain")
	require.NoError(t, err)
	_, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{first.CurrentVersionID}})
	require.NoError(t, err)
	initial, err := s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	result := peoplestore.ExtractionResult{BlobHash: first.BlobHash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "shared text"}
	require.NoError(t, s.RecordExtraction(ctx, result))
	_, err = s.ActiveRendition(ctx, first.CurrentVersionID, initial.ProfileFingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	view, err := s.ActiveRendition(ctx, second.CurrentVersionID, initial.ProfileFingerprint)
	require.NoError(t, err)
	require.Len(t, view.Build.LexicalSegments, 1)
	require.Equal(t, result.Text, view.Build.LexicalSegments[0].Text)
	_, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{second.CurrentVersionID}})
	require.NoError(t, err)
	// A late worker result and a later startup seed must both respect purge.
	require.NoError(t, s.RecordExtraction(ctx, result))
	require.NoError(t, s.SeedTextExtractionQueue(ctx, "plain-text", 1))
	_, err = s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	pending, err := s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, pending)
	var cached, heads int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM extracted_text), (SELECT count(*) FROM rendition_heads)`).Scan(&cached, &heads))
	require.Zero(t, cached)
	require.Zero(t, heads)
	storetest.CheckRetentionMetadata(t, s)
}

func checkTextChangedResultPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	node, err := s.CreateFile(ctx, s.RootID(), "notes.txt", storetest.FakeHash("84"), 11, "text/plain")
	require.NoError(t, err)
	result := peoplestore.ExtractionResult{BlobHash: node.BlobHash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "first text"}
	require.NoError(t, s.RecordExtraction(ctx, result))
	initial, err := s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	before, err := s.ActiveRendition(ctx, node.CurrentVersionID, initial.ProfileFingerprint)
	require.NoError(t, err)
	require.Len(t, before.Build.LexicalSegments, 1)
	require.Equal(t, "first text", before.Build.LexicalSegments[0].Text)

	result.Text = "replacement text"
	require.NoError(t, s.RecordExtraction(ctx, result))
	after, err := s.ActiveRendition(ctx, node.CurrentVersionID, initial.ProfileFingerprint)
	require.NoError(t, err)
	require.Len(t, after.Build.LexicalSegments, 1)
	require.Equal(t, "replacement text", after.Build.LexicalSegments[0].Text)
	pending, err := s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, pending, "changed results must retire the completed queue entry")
	storetest.CheckRetentionMetadata(t, s)
}

func TestSupportsTextExtractionMIME(t *testing.T) {
	t.Parallel()
	for _, mediaType := range []string{
		"text/plain",
		"text/markdown",
		"application/json",
		"application/x-ndjson",
		"application/jsonl",
		"application/xml",
		"application/xml; charset=utf-8",
		"application/yaml",
		"application/x-tex",
		"application/x-ruby",
		"text/x-ruby",
		"application/x-shellscript",
		"application/x-sh",
		"text/x-shellscript",
		"text/x-sh",
		"application/x-subrip",
		"text/x-srt",
	} {
		require.True(t, processingstore.SupportsTextExtractionMIME(mediaType), "expected %q to support text extraction", mediaType)
	}
	for _, mediaType := range []string{
		"application/xhtml+xml",
		"application/rtf",
		"application/pdf",
		"application/octet-stream",
		"image/svg+xml",
	} {
		require.False(t, processingstore.SupportsTextExtractionMIME(mediaType), "expected %q not to support text extraction", mediaType)
	}
}

func TestHTMLExpansionLimit(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	page := strings.Repeat("&nGt;", (16<<20)/6+1)
	node, err := s.CreateFile(ctx, s.RootID(), "page.html", storetest.TestSHA256([]byte(page)), int64(len(page)), "text/html")
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: node.BlobHash, Extractor: processingstore.LegacyPlainTextExtractor, ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK, Text: page}))
	var status string
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT status FROM extracted_text WHERE blob_hash=$1", node.BlobHash).Scan(&status))
	require.Equal(t, processingstore.ExtractionFailed, status)
}

func TestHTMLSearch(t *testing.T) {
	t.Parallel()
	const page = "<style>p {color:red}</style><script>function run(){}</script><p>ban<b>ana</b> caf&eacute;</p>"
	const html = "Text/HTML; charset=utf-8"
	type file struct{ name, mime string }
	htmlPage := file{"page.html", html}
	plain := file{"notes", "text/plain"}
	for _, tc := range []struct {
		name, content string
		files         []file
		raw           bool
	}{
		{"plain", page, []file{plain}, true},
		{"plain first", page, []file{plain, htmlPage}, false},
		{"migration before extraction", page, []file{{"page.txt", "text/plain"}, htmlPage}, false},
		{"HTML first", page, []file{htmlPage, plain}, false},
		{"extensionless", page, []file{{"article", html}}, false},
		{"code", page, []file{{"example.js", html}}, true},
		{"deep copy", strings.Repeat("<div>", 600) + page, []file{plain, htmlPage}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			s := storetest.New(t)
			hash := storetest.TestSHA256([]byte(tc.content))
			for _, f := range tc.files {
				if tc.name == "deep copy" && f.mime == html {
					_, err := s.MigrateLegacyPlainText(ctx)
					require.NoError(t, err)
				}
				_, err := s.CreateFile(ctx, s.RootID(), f.name, hash, int64(len(tc.content)), f.mime)
				require.NoError(t, err)
				if tc.name == "migration before extraction" && f.mime == html {
					_, err = s.MigrateLegacyPlainText(ctx)
					require.NoError(t, err)
				}
				pending, err := s.PendingTextExtractions(ctx, 10)
				require.NoError(t, err)
				require.Len(t, pending, 1)
				require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: pending[0].BlobHash, Extractor: processingstore.LegacyPlainTextExtractor, ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK, Text: tc.content}))
			}
			pending, err := s.PendingTextExtractions(ctx, 10)
			require.NoError(t, err)
			require.Empty(t, pending)
			check := func(word string, count int) {
				t.Helper()
				hits, _, err := s.SearchPage(ctx, word, 10)
				require.NoError(t, err)
				assert.Len(t, hits, count, word)
			}
			visible, raw := len(tc.files), 0
			if tc.raw {
				visible, raw = raw, visible
			}
			if tc.name == "deep copy" {
				visible = 0
			}
			check("banana", visible)
			check("café", visible)
			check("function", raw)
			check("color", raw)
		})
	}
}

func checkHTMLDiscovery(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := t.Context()
	const page = "ban<b>ana</b>"
	node, err := s.CreateFile(ctx, s.RootID(), "page.txt", storetest.TestSHA256([]byte(page)), int64(len(page)), "text/plain")
	require.NoError(t, err)
	pending, err := s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	_, err = s.CreateFile(ctx, s.RootID(), "page.HTM", node.BlobHash, node.Size, "Text/HTML\t; charset=utf-8")
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: pending[0].BlobHash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: page}))
	var text string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT text FROM extracted_text WHERE blob_hash=$1`, node.BlobHash).Scan(&text))
	require.Equal(t, "banana", text)
}
