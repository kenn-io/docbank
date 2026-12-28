package store

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
)

func compileFixtureQuery(t *testing.T, s *Store, text string, filters query.Filters) photostore.CompiledQuery {
	t.Helper()
	value, err := query.Parse([]byte(`{"syntax":"advanced"}`))
	require.NoError(t, err)
	value.Text, value.Filters = text, filters
	compiled, err := querystore.CompileQuery(t.Context(), value, querystore.QueryResolver{Q: s.DB, Postgres: s.PostgresSchema != ""})
	require.NoError(t, err)
	return compiled
}

func compiledFixtureIDs(t *testing.T, q corestore.MetadataQuerier, compiled photostore.CompiledQuery, generation string) []int64 {
	t.Helper()
	predicate, args, err := compiled.Bind(generation)
	require.NoError(t, err)
	rows, err := q.QueryContext(t.Context(), `SELECT n.id FROM `+corestore.NodeFrom+` WHERE `+predicate+` ORDER BY n.id`, args...)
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
	_, err := s.CreateSavedQuery(ctx, "Choice", "", querystore.SavedQueryKindQuery,
		[]byte(`{"syntax":"advanced","text":"name:(alpha OR beta)","filters":{"size_max":15}}`))
	require.NoError(t, err)
	compiled := compileFixtureQuery(t, s, `saved:Choice OR tag:urgent`, query.Filters{MIMETypes: []string{"application/pdf"}})
	require.Equal(t, []int64{beta.ID}, compiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = compileFixtureQuery(t, s, `saved:Choice OR tag:urgent`, query.Filters{})
	require.Equal(t, []int64{alpha.ID, beta.ID}, compiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = compileFixtureQuery(t, s, `saved:Choice`, query.Filters{SizeMin: 11})
	require.Empty(t, compiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = compileFixtureQuery(t, s, `saved:Choice`, query.Filters{})
	require.Equal(t, []int64{alpha.ID}, compiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = compileFixtureQuery(t, s, `name:alpha OR NOT tag:urgent`, query.Filters{})
	require.Len(t, compiledFixtureIDs(t, s.DB, compiled, ""), 2)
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
	require.Len(t, compiledFixtureIDs(t, s.DB, compiled, ""), 2)
	compiled = compileFixtureQuery(t, s, `collection:First`, query.Filters{ExcludeCollectionIDs: []string{second.ID()}})
	require.Empty(t, compiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = compileFixtureQuery(t, s, `collection:First`, query.Filters{})
	require.Equal(t, []int64{node.ID}, compiledFixtureIDs(t, s.DB, compiled, ""))
}

// Match paths at a separator boundary and compare fractional times exactly.
func TestCompiledQuerySQLitePathMediaAndTime(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)

	dir := mustDir(t, s, s.RootID(), "case_1")
	otherDir := mustDir(t, s, s.RootID(), "caseX1")
	inside := mustFile(t, s, dir.ID, "REPORT.PDF", fakeHash("d4"), 10, "application/octet-stream")
	mustFile(t, s, otherDir.ID, "REPORT.PDF", fakeHash("e5"), 10, "application/pdf")
	mustExec(t, s.DB, `UPDATE nodes SET modified_at=? WHERE id=?`, "2026-01-02T03:04:05.000000001Z", inside.ID)
	compiled := compileFixtureQuery(t, s, `path:/case_1 AND media_family:document AND extension:pdf`, query.Filters{
		ModifiedAfter: "2026-01-02T04:04:05+01:00", ModifiedBefore: "2026-01-02T04:04:05.000000002+01:00",
	})
	require.Equal(t, []int64{inside.ID}, compiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = compileFixtureQuery(t, s, `path:/case_1`, query.Filters{ModifiedBefore: "2026-01-02T03:04:05.000000001Z"})
	require.Empty(t, compiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = compileFixtureQuery(t, s, `path:/`, query.Filters{ExcludePaths: []string{"/case_1"}})
	require.Len(t, compiledFixtureIDs(t, s.DB, compiled, ""), 1)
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
			require.Equal(t, want, compiledFixtureIDs(t, s.DB, compiled, ""))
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
		require.Equal(t, []int64{adjacent.ID}, compiledFixtureIDs(t, s.DB, compiled, ""), text)
	}
	value, err := query.Parse([]byte(`{"text":"alpha gamma"}`))
	require.NoError(t, err)
	compiled, err := querystore.CompileQuery(ctx, value, querystore.QueryResolver{Q: s.DB})
	require.NoError(t, err)
	require.Empty(t, compiledFixtureIDs(t, s.DB, compiled, ""), "simple mode retains same-source implicit AND")
	compiled = compileFixtureQuery(t, s, `name:"' OR 1=1 --"`, query.Filters{})
	require.Empty(t, compiledFixtureIDs(t, s.DB, compiled, ""), "entered text must remain an FTS value, never SQL")
}

func seedCompiledLegacyText(t *testing.T, s *Store, node corestore.Node, text string) {
	t.Helper()
	mustExec(t, s.DB, `INSERT INTO content_index(blob_hash,extractor,text) VALUES(?,?,?)`, node.BlobHash, "synthetic-test", text)
	mustExec(t, s.DB, `INSERT OR IGNORE INTO text_searchable_versions(version_id) VALUES(?)`, node.CurrentVersionID)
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
	attachment := processingstore.RenditionAttachmentRecord{ID: catalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: versions[0], BuildID: build.ID, Profile: profile, AttachedAt: embeddingCatalogTime}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, attachment, corestore.RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: attachment.ID, PublishedAt: embeddingCatalogTime}, generation.ID))
	legacy := mustFile(t, s, s.RootID(), "legacy.txt", fakeHash("b8"), 10, "text/plain")
	seedCompiledLegacyText(t, s, legacy, "mercury phrase")
	node := mustNodeAt(t, s, "/synthetic-source-a.pdf")
	compiled := compileFixtureQuery(t, s, `"mercury phrase"`, query.Filters{})
	require.NoError(t, s.WithLexicalGenerationRead(ctx, func(q corestore.MetadataQuerier, selected processingstore.LexicalGeneration) error {
		require.Equal(t, []int64{node.ID}, compiledFixtureIDs(t, q, compiled, selected.ID))
		return nil
	}))
	mustReplace(t, s, node.ID, node.Revision, fakeHash("c8"), 11, "application/pdf")
	require.NoError(t, s.WithLexicalGenerationRead(ctx, func(q corestore.MetadataQuerier, selected processingstore.LexicalGeneration) error {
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

	population, err := photostore.MatchedPopulation(compiled, "", nil)
	require.NoError(t, err)
	statement, args, err := photostore.BindQueryPopulation(population, photostore.CoverageSelection{}, "")
	require.NoError(t, err)
	rows, err := s.DB.QueryContext(t.Context(), statement, args...)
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
