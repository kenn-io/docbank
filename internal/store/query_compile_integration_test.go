package store

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/query"
)

func compileFixtureQuery(t *testing.T, s *Store, text string, filters query.Filters) CompiledQuery {
	t.Helper()
	value, err := query.Parse([]byte(`{"syntax":"advanced"}`))
	require.NoError(t, err)
	value.Text, value.Filters = text, filters
	compiled, err := compileQuery(t.Context(), value, queryResolver{q: s.db, postgres: s.postgresSchema != ""})
	require.NoError(t, err)
	return compiled
}

func compiledFixtureIDs(t *testing.T, q metadataQuerier, compiled CompiledQuery, generation string) []int64 {
	t.Helper()
	predicate, args, err := compiled.Bind(generation)
	require.NoError(t, err)
	rows, err := q.QueryContext(t.Context(), `SELECT n.id FROM `+nodeFrom+` WHERE `+predicate+` ORDER BY n.id`, args...)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	ids := []int64{}
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

// Hoisting saved facets or flattening a mixed-field OR changes these members.
func TestCompiledQuerySQLiteReferenceAndFacetScopes(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	alpha := mustFile(t, s, s.RootID(), "alpha.txt", fakeHash("a1"), 10, "text/plain")
	beta := mustFile(t, s, s.RootID(), "beta.pdf", fakeHash("b2"), 20, "application/pdf")
	mustFile(t, s, s.RootID(), "gamma.txt", fakeHash("c3"), 5, "text/plain")
	tag := mustTag(t, s, "urgent")
	mustAssignTag(t, s, tag.ID, beta.ID, beta.Revision)
	_, err := s.CreateSavedQuery(ctx, "Choice", "", SavedQueryKindQuery,
		[]byte(`{"syntax":"advanced","text":"name:(alpha OR beta)","filters":{"size_max":15}}`))
	require.NoError(t, err)
	compiled := compileFixtureQuery(t, s, `saved:Choice OR tag:urgent`, query.Filters{MIMETypes: []string{"application/pdf"}})
	require.Equal(t, []int64{beta.ID}, compiledFixtureIDs(t, s.db, compiled, ""))
	compiled = compileFixtureQuery(t, s, `saved:Choice OR tag:urgent`, query.Filters{})
	require.Equal(t, []int64{alpha.ID, beta.ID}, compiledFixtureIDs(t, s.db, compiled, ""))
	compiled = compileFixtureQuery(t, s, `saved:Choice`, query.Filters{SizeMin: 11})
	require.Empty(t, compiledFixtureIDs(t, s.db, compiled, ""))
	compiled = compileFixtureQuery(t, s, `saved:Choice`, query.Filters{})
	require.Equal(t, []int64{alpha.ID}, compiledFixtureIDs(t, s.db, compiled, ""))
	compiled = compileFixtureQuery(t, s, `name:alpha OR NOT tag:urgent`, query.Filters{})
	require.Len(t, compiledFixtureIDs(t, s.db, compiled, ""), 2)
}

func TestCompiledQuerySQLiteCollectionUnionDeduplicatesMembership(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	first := createCollectionRun(t, s, "first.txt", "a1")
	second := createCollectionRun(t, s, "second.txt", "b2")
	node := mustNodeAt(t, s, "/first.txt")
	addCollectionMembership(t, s, second, node.ID, "/synthetic/other/first.txt", nil)
	addCollectionMembership(t, s, first, node.ID, "/synthetic/duplicate/first.txt", nil)
	_, err := s.SetCollectionLabel(t.Context(), first.ID(), 1, new("First"))
	require.NoError(t, err)
	_, err = s.SetCollectionLabel(t.Context(), second.ID(), 1, new("Second"))
	require.NoError(t, err)
	compiled := compileFixtureQuery(t, s, `collection:(First OR Second)`, query.Filters{})
	require.Len(t, compiledFixtureIDs(t, s.db, compiled, ""), 2)
	compiled = compileFixtureQuery(t, s, `collection:First`, query.Filters{ExcludeCollectionIDs: []string{second.ID()}})
	require.Empty(t, compiledFixtureIDs(t, s.db, compiled, ""))
	compiled = compileFixtureQuery(t, s, `collection:First`, query.Filters{})
	require.Equal(t, []int64{node.ID}, compiledFixtureIDs(t, s.db, compiled, ""))
}

// Match paths at a separator boundary and compare fractional times exactly.
func TestCompiledQuerySQLitePathMediaAndTime(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)

	dir := mustDir(t, s, s.RootID(), "case_1")
	otherDir := mustDir(t, s, s.RootID(), "caseX1")
	inside := mustFile(t, s, dir.ID, "REPORT.PDF", fakeHash("d4"), 10, "application/octet-stream")
	mustFile(t, s, otherDir.ID, "REPORT.PDF", fakeHash("e5"), 10, "application/pdf")
	mustExec(t, s.db, `UPDATE nodes SET modified_at=? WHERE id=?`, "2026-01-02T03:04:05.000000001Z", inside.ID)
	compiled := compileFixtureQuery(t, s, `path:/case_1 AND media_family:document AND extension:pdf`, query.Filters{
		ModifiedAfter: "2026-01-02T04:04:05+01:00", ModifiedBefore: "2026-01-02T04:04:05.000000002+01:00",
	})
	require.Equal(t, []int64{inside.ID}, compiledFixtureIDs(t, s.db, compiled, ""))
	compiled = compileFixtureQuery(t, s, `path:/case_1`, query.Filters{ModifiedBefore: "2026-01-02T03:04:05.000000001Z"})
	require.Empty(t, compiledFixtureIDs(t, s.db, compiled, ""))
	compiled = compileFixtureQuery(t, s, `path:/`, query.Filters{ExcludePaths: []string{"/case_1"}})
	require.Len(t, compiledFixtureIDs(t, s.db, compiled, ""), 1)
}

func TestCompiledQuerySQLiteExtensionRequiresBasename(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	want := []int64{}
	for _, name := range []string{".pdf", ".PDF", "README", "report.", "report.pdf", ".report.pdf", "REPORT.PDF"} {
		node := mustFile(t, s, s.RootID(), name, fakeHash("a1"), 10, "application/octet-stream")
		if name == "report.pdf" || name == ".report.pdf" || name == "REPORT.PDF" {
			want = append(want, node.ID)
		}
	}
	for _, testCase := range []struct {
		name    string
		text    string
		filters query.Filters
	}{
		{name: "expression", text: "extension:pdf"},
		{name: "filter", filters: query.Filters{Extensions: []string{"pdf"}}},
		{name: "media family", text: "media_family:document"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			compiled := compileFixtureQuery(t, s, testCase.text, testCase.filters)
			require.Equal(t, want, compiledFixtureIDs(t, s.db, compiled, ""))
		})
	}
}

func TestCompiledQuerySQLitePhrasesNearAndSimpleSourceSemantics(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	adjacent := mustFile(t, s, s.RootID(), "alpha beta.txt", fakeHash("f6"), 10, "text/plain")
	mustFile(t, s, s.RootID(), "alpha distant distant beta.txt", fakeHash("a7"), 10, "text/plain")
	seedCompiledLegacyText(t, s, adjacent, "gamma")
	for _, text := range []string{`name:"alpha beta"`, `name:(alpha NEAR/0 beta)`, `name:alpha AND gamma`} {
		compiled := compileFixtureQuery(t, s, text, query.Filters{})
		require.Equal(t, []int64{adjacent.ID}, compiledFixtureIDs(t, s.db, compiled, ""), text)
	}
	value, err := query.Parse([]byte(`{"text":"alpha gamma"}`))
	require.NoError(t, err)
	compiled, err := compileQuery(ctx, value, queryResolver{q: s.db})
	require.NoError(t, err)
	require.Empty(t, compiledFixtureIDs(t, s.db, compiled, ""), "simple mode retains same-source implicit AND")
	compiled = compileFixtureQuery(t, s, `name:"' OR 1=1 --"`, query.Filters{})
	require.Empty(t, compiledFixtureIDs(t, s.db, compiled, ""), "entered text must remain an FTS value, never SQL")
}

func seedCompiledLegacyText(t *testing.T, s *Store, node Node, text string) {
	t.Helper()
	mustExec(t, s.db, `INSERT INTO content_fts(blob_hash,extractor,text) VALUES(?,?,?)`, node.BlobHash, "synthetic-test", text)
	mustExec(t, s.db, `INSERT OR IGNORE INTO text_searchable_versions(version_id) VALUES(?)`, node.CurrentVersionID)
}

// A selected rendition generation makes the legacy cache non-serving, and
// historical attachment text must not match a replacement current version.
func TestCompiledQuerySQLiteCurrentRenditionGeneration(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := catalogProcessingProfile(t, false)
	build := lexicalSearchBuild(s, profile, catalogBuildID, "mercury phrase")
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	generation, err := s.StageLexicalGeneration(ctx, fakeHash("a9"))
	require.NoError(t, err)
	attachment := RenditionAttachmentRecord{ID: catalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: versions[0], BuildID: build.ID, Profile: profile, AttachedAt: embeddingCatalogTime}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, attachment, RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: attachment.ID, PublishedAt: embeddingCatalogTime}, generation.ID))
	legacy := mustFile(t, s, s.RootID(), "legacy.txt", fakeHash("b8"), 10, "text/plain")
	seedCompiledLegacyText(t, s, legacy, "mercury phrase")
	node := mustNodeAt(t, s, "/synthetic-source-a.pdf")
	compiled := compileFixtureQuery(t, s, `"mercury phrase"`, query.Filters{})
	require.NoError(t, s.withLexicalGenerationRead(ctx, func(q metadataQuerier, selected LexicalGeneration) error {
		require.Equal(t, []int64{node.ID}, compiledFixtureIDs(t, q, compiled, selected.ID))
		return nil
	}))
	mustReplace(t, s, node.ID, node.Revision, fakeHash("c8"), 11, "application/pdf")
	require.NoError(t, s.withLexicalGenerationRead(ctx, func(q metadataQuerier, selected LexicalGeneration) error {
		require.Empty(t, compiledFixtureIDs(t, q, compiled, selected.ID))
		return nil
	}))
}

// Relation-backed predicates compile successfully but cannot be executed via
// the legacy predicate-only Bind surface without the shared relation bindings.
func TestCompiledQuerySQLiteRequiresPopulationRelations(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	first := mustFile(t, s, s.RootID(), "first.txt", fakeHash("relation-shared"), 10, "text/plain")
	second := mustFile(t, s, s.RootID(), "second.txt", first.BlobHash, first.Size, first.MimeType)
	compiled := compileFixtureQuery(t, s, `has_duplicates:true`, query.Filters{})
	_, _, err := compiled.Bind("")
	require.ErrorContains(t, err, "matched population bindings")

	population, err := matchedPopulation(compiled, "", nil)
	require.NoError(t, err)
	statement, args, err := bindQueryPopulation(population, CoverageSelection{}, "")
	require.NoError(t, err)
	rows, err := s.db.QueryContext(t.Context(), statement, args...)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var got []int64
	for rows.Next() {
		var nodeID int64
		var versionID string
		require.NoError(t, rows.Scan(&nodeID, &versionID))
		got = append(got, nodeID)
	}
	require.NoError(t, rows.Err())
	require.ElementsMatch(t, []int64{first.ID, second.ID}, got)
}

func checkUnspacedContentSearch(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	const sentence = "去年在北京拍的照片"
	text := strings.Repeat("before ", 100) + "\x00" + strings.Repeat("日", 70) + "a" + sentence + "a" + strings.Repeat("日", 70) + " photographs 李小龙 東京都庁 大阪 report Éclair店 小か\u3099っこう がき\u3099 " + strings.Repeat("far ", 200) + "travel"

	for _, source := range []string{"legacy", "rendition"} {
		t.Run(source, func(t *testing.T) {
			s := open(t)
			ctx := t.Context()
			var node Node
			var err error
			if source == "legacy" {
				node, err = s.CreateFile(ctx, s.RootID(), "album.txt", fakeHash("a1"), 10, "text/plain")
				require.NoError(t, err)
				seedCachedPlainText(t, s, node.BlobHash, text)
			} else {
				versions := seedRenditionCatalogVersions(t, s)
				node, err = s.NodeByPath(ctx, "/synthetic-source-a.pdf")
				require.NoError(t, err)
				profile := catalogProcessingProfile(t, false)
				build := lexicalSearchBuild(s, profile, catalogBuildID, text)
				second := build.LexicalSegments[0]
				second.ID, second.Order = "lexical_segment_"+fakeHash("42"), 1
				second.Text = "separate passage 上海"
				second.CharStart, second.CharEnd = second.CharEnd, second.CharEnd+len([]rune(second.Text))
				second.Checksum = testSHA256([]byte(second.Text))
				build.LexicalSegments = append(build.LexicalSegments, second)
				require.NoError(t, s.StageRenditionBuild(ctx, build))
				attachment := RenditionAttachmentRecord{ID: catalogAttachmentFirst, VaultID: s.VaultID(),
					ContentVersionID: versions[0], BuildID: build.ID, Profile: profile, AttachedAt: embeddingCatalogTime}
				require.NoError(t, publishAttachmentForTest(t, s, attachment))
			}
			check := func(term string, want ...int64) {
				t.Helper()
				hits, _, err := s.SearchPageWithOptions(ctx, term, 10, SearchOptions{})
				require.NoError(t, err)
				var ids []int64
				for _, hit := range hits {
					ids = append(ids, hit.Node.ID)
				}
				assert.ElementsMatch(t, want, ids, "search %q", term)
				value, err := query.Parse([]byte(`{"syntax":"simple"}`))
				require.NoError(t, err)
				value.Text = term
				compiled, err := compileQuery(ctx, value, queryResolver{q: s.db, postgres: s.postgresSchema != ""})
				require.NoError(t, err)
				require.NoError(t, s.withLexicalGenerationRead(ctx, func(q metadataQuerier, generation LexicalGeneration) error {
					assert.ElementsMatch(t, want, compiledFixtureIDs(t, q, compiled, generation.ID), "simple %q", term)
					return nil
				}))
			}
			for _, term := range []string{sentence, "北京", "北京 photo", "photo 北京", "小龙", "龙", "東京", "京都", "「京都」", "京都、大阪", "éclair店", "the 京都", `小龙 "report"`, "北京 travel"} {
				check(term, node.ID)
			}
			for _, term := range []string{"北京 separate", "上海 photo", "北京 absent", `"北京"`, `北京"`, "京都、上海"} {
				check(term)
			}
			if s.postgresSchema != "" {
				check("がっこう", node.ID)
				check("がぎ", node.ID)
				check("か")
			}
			for _, term := range []string{"what 東京", "the, 東京"} {
				hits, _, err := s.SearchPageWithOptions(ctx, term, 10, SearchOptions{})
				require.NoError(t, err)
				assert.Len(t, hits, 1, term)
			}
			if s.postgresSchema != "" {
				stmt, err := postgresContentSearch(prepareContentTerms("がっこう", ""), "", SearchOptions{})
				require.NoError(t, err)
				assert.NotContains(t, stmt.SQL, "normalize(d.search_text")
			}
			for _, term := range []string{"北京", "北京 photo", "北京 travel"} {
				hits, _, err := s.SearchExplainedLexicalCandidates(ctx, term, 10, SearchOptions{}, false)
				require.NoError(t, err)
				require.Len(t, hits, 1)
				assert.True(t, utf8.ValidString(hits[0].Excerpt))
				assert.NotContains(t, hits[0].Excerpt, "\x01")
				assert.NotContains(t, hits[0].Excerpt, "\x02")
				assert.Contains(t, hits[0].Excerpt, sentence)
				if source == "rendition" {
					assert.Equal(t, catalogBuildID, hits[0].BuildID)
					assert.Equal(t, "lexical_segment_"+fakeHash("41"), hits[0].SegmentID)
				}
			}
			advanced := compileFixtureQuery(t, s, "北京", query.Filters{})
			require.NoError(t, s.withLexicalGenerationRead(ctx, func(q metadataQuerier, generation LexicalGeneration) error {
				require.Empty(t, compiledFixtureIDs(t, q, advanced, generation.ID))
				return nil
			}))
			for _, mime := range []string{"image/png", "text/plain", "application/pdf"} {
				hits, _, err := s.SearchPageWithOptions(ctx, "北京", 10, SearchOptions{MIMEType: mime})
				require.NoError(t, err)
				assert.Equal(t, mime == node.MimeType, len(hits) == 1, mime)
			}
			if source == "rendition" {
				opts := SearchOptions{SelectedBuilds: []SearchSelectedBuild{{ContentVersionID: node.CurrentVersionID, BuildID: catalogBuildID}}}
				hits, _, err := s.SearchExplainedLexicalCandidates(ctx, "北京", 10, opts, false)
				require.NoError(t, err)
				require.Len(t, hits, 1)
				opts.SelectedBuilds[0].BuildID = fakeHash("d8")
				hits, _, err = s.SearchExplainedLexicalCandidates(ctx, "北京", 10, opts, false)
				require.NoError(t, err)
				require.Empty(t, hits)
			}
			name, err := s.CreateFile(ctx, s.RootID(), "北京.txt", fakeHash("e7"), 1, "text/plain")
			require.NoError(t, err)
			_, err = s.CreateFile(ctx, s.RootID(), "去年在北京.txt", fakeHash("e8"), 1, "text/plain")
			require.NoError(t, err)
			check("北京", name.ID, node.ID)
			check("北京 photo", node.ID)
			hits, more, err := s.SearchPage(ctx, "北京", 1)
			require.NoError(t, err)
			require.Len(t, hits, 1)
			assert.Equal(t, SearchMatchName, hits[0].Match)
			assert.True(t, more)
			_, _, err = s.Trash(ctx, node.ID, UnconditionalRev)
			require.NoError(t, err)
			check("北京", name.ID)
		})
	}
}
