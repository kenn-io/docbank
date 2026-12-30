package querystore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/storetest"
)

// Hoisting saved facets or flattening a mixed-field OR changes these members.
func TestCompiledQuerySQLiteReferenceAndFacetScopes(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	alpha := storetest.MustFile(t, s, s.RootID(), "alpha.txt", storetest.FakeHash("a1"), 10, "text/plain")
	beta := storetest.MustFile(t, s, s.RootID(), "beta.pdf", storetest.FakeHash("b2"), 20, "application/pdf")
	storetest.MustFile(t, s, s.RootID(), "gamma.txt", storetest.FakeHash("c3"), 5, "text/plain")
	tag := storetest.MustTag(t, s, "urgent")
	storetest.MustAssignTag(t, s, tag.ID, beta.ID, beta.Revision)
	_, err := s.CreateSavedQuery(ctx, "Choice", "", querystore.SavedQueryKindQuery,
		[]byte(`{"syntax":"advanced","text":"name:(alpha OR beta)","filters":{"size_max":15}}`))
	require.NoError(t, err)
	compiled := storetest.CompileFixtureQuery(t, s, `saved:Choice OR tag:urgent`, query.Filters{MIMETypes: []string{"application/pdf"}})
	require.Equal(t, []int64{beta.ID}, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = storetest.CompileFixtureQuery(t, s, `saved:Choice OR tag:urgent`, query.Filters{})
	require.Equal(t, []int64{alpha.ID, beta.ID}, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = storetest.CompileFixtureQuery(t, s, `saved:Choice`, query.Filters{SizeMin: 11})
	require.Empty(t, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = storetest.CompileFixtureQuery(t, s, `saved:Choice`, query.Filters{})
	require.Equal(t, []int64{alpha.ID}, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = storetest.CompileFixtureQuery(t, s, `name:alpha OR NOT tag:urgent`, query.Filters{})
	require.Len(t, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""), 2)
}

func TestCompiledQuerySQLiteCollectionUnionDeduplicatesMembership(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	first := createCollectionRun(t, s, "first.txt", "a1")
	second := createCollectionRun(t, s, "second.txt", "b2")
	node := storetest.MustNodeAt(t, s, "/first.txt")
	storetest.AddCollectionMembership(t, s, second, node.ID, "/synthetic/other/first.txt", nil)
	storetest.AddCollectionMembership(t, s, first, node.ID, "/synthetic/duplicate/first.txt", nil)
	_, err := s.SetCollectionLabel(t.Context(), first.ID(), 1, new("First"))
	require.NoError(t, err)
	_, err = s.SetCollectionLabel(t.Context(), second.ID(), 1, new("Second"))
	require.NoError(t, err)
	compiled := storetest.CompileFixtureQuery(t, s, `collection:(First OR Second)`, query.Filters{})
	require.Len(t, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""), 2)
	compiled = storetest.CompileFixtureQuery(t, s, `collection:First`, query.Filters{ExcludeCollectionIDs: []string{second.ID()}})
	require.Empty(t, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = storetest.CompileFixtureQuery(t, s, `collection:First`, query.Filters{})
	require.Equal(t, []int64{node.ID}, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
}

// Match paths at a separator boundary and compare fractional times exactly.
func TestCompiledQuerySQLitePathMediaAndTime(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)

	dir := storetest.MustDir(t, s, s.RootID(), "case_1")
	otherDir := storetest.MustDir(t, s, s.RootID(), "caseX1")
	inside := storetest.MustFile(t, s, dir.ID, "REPORT.PDF", storetest.FakeHash("d4"), 10, "application/octet-stream")
	storetest.MustFile(t, s, otherDir.ID, "REPORT.PDF", storetest.FakeHash("e5"), 10, "application/pdf")
	storetest.MustExec(t, s.DB, `UPDATE nodes SET modified_at=? WHERE id=?`, "2026-01-02T03:04:05.000000001Z", inside.ID)
	compiled := storetest.CompileFixtureQuery(t, s, `path:/case_1 AND media_family:document AND extension:pdf`, query.Filters{
		ModifiedAfter: "2026-01-02T04:04:05+01:00", ModifiedBefore: "2026-01-02T04:04:05.000000002+01:00",
	})
	require.Equal(t, []int64{inside.ID}, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = storetest.CompileFixtureQuery(t, s, `path:/case_1`, query.Filters{ModifiedBefore: "2026-01-02T03:04:05.000000001Z"})
	require.Empty(t, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = storetest.CompileFixtureQuery(t, s, `path:/`, query.Filters{ExcludePaths: []string{"/case_1"}})
	require.Len(t, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""), 1)
}

func TestCompiledQuerySQLiteExtensionRequiresBasename(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	want := []int64{}
	for _, name := range []string{".pdf", ".PDF", "README", "report.", "report.pdf", ".report.pdf", "REPORT.PDF"} {
		node := storetest.MustFile(t, s, s.RootID(), name, storetest.FakeHash("a1"), 10, "application/octet-stream")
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
			compiled := storetest.CompileFixtureQuery(t, s, testCase.text, testCase.filters)
			require.Equal(t, want, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
		})
	}
}

func TestCompiledQuerySQLitePhrasesNearAndSimpleSourceSemantics(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	adjacent := storetest.MustFile(t, s, s.RootID(), "alpha beta.txt", storetest.FakeHash("f6"), 10, "text/plain")
	storetest.MustFile(t, s, s.RootID(), "alpha distant distant beta.txt", storetest.FakeHash("a7"), 10, "text/plain")
	storetest.SeedCompiledLegacyText(t, s, adjacent, "gamma")
	for _, text := range []string{`name:"alpha beta"`, `name:(alpha NEAR/0 beta)`, `name:alpha AND gamma`} {
		compiled := storetest.CompileFixtureQuery(t, s, text, query.Filters{})
		require.Equal(t, []int64{adjacent.ID}, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""), text)
	}
	value, err := query.Parse([]byte(`{"text":"alpha gamma"}`))
	require.NoError(t, err)
	compiled, err := querystore.CompileQuery(ctx, value, querystore.QueryResolver{Q: s.DB})
	require.NoError(t, err)
	require.Empty(t, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""), "simple mode retains same-source implicit AND")
	compiled = storetest.CompileFixtureQuery(t, s, `name:"' OR 1=1 --"`, query.Filters{})
	require.Empty(t, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""), "entered text must remain an FTS value, never SQL")
}

// A selected rendition generation makes the legacy cache non-serving, and
// historical attachment text must not match a replacement current version.
func TestCompiledQuerySQLiteCurrentRenditionGeneration(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "mercury phrase")
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	generation, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("a9"))
	require.NoError(t, err)
	attachment := processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: versions[0], BuildID: build.ID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, attachment, corestore.RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: attachment.ID, PublishedAt: storetest.EmbeddingCatalogTime}, generation.ID))
	legacy := storetest.MustFile(t, s, s.RootID(), "legacy.txt", storetest.FakeHash("b8"), 10, "text/plain")
	storetest.SeedCompiledLegacyText(t, s, legacy, "mercury phrase")
	node := storetest.MustNodeAt(t, s, "/synthetic-source-a.pdf")
	compiled := storetest.CompileFixtureQuery(t, s, `"mercury phrase"`, query.Filters{})
	require.NoError(t, s.WithLexicalGenerationRead(ctx, func(q corestore.MetadataQuerier, selected processingstore.LexicalGeneration) error {
		require.Equal(t, []int64{node.ID}, storetest.CompiledFixtureIDs(t, q, compiled, selected.ID))
		return nil
	}))
	storetest.MustReplace(t, s, node.ID, node.Revision, storetest.FakeHash("c8"), 11, "application/pdf")
	require.NoError(t, s.WithLexicalGenerationRead(ctx, func(q corestore.MetadataQuerier, selected processingstore.LexicalGeneration) error {
		require.Empty(t, storetest.CompiledFixtureIDs(t, q, compiled, selected.ID))
		return nil
	}))
}

// Relation-backed predicates compile successfully but cannot be executed via
// the legacy predicate-only Bind surface without the shared relation bindings.
func TestCompiledQuerySQLiteRequiresPopulationRelations(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	first := storetest.MustFile(t, s, s.RootID(), "first.txt", storetest.FakeHash("relation-shared"), 10, "text/plain")
	second := storetest.MustFile(t, s, s.RootID(), "second.txt", first.BlobHash, first.Size, first.MimeType)
	compiled := storetest.CompileFixtureQuery(t, s, `has_duplicates:true`, query.Filters{})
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
