package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/unicode/norm"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"go.kenn.io/kit/search/textmatch"
	"go.kenn.io/kit/search/textmatch/textmatchtest"
)

// Document search matches from the start of a word and ignores punctuation, so
// these examples of kit's substring rule don't apply to it. People search keeps
// punctuation and full-width forms, and finds Chinese inside a name.
func outsideWordSearch(example textmatchtest.Example, people bool) bool {
	switch norm.NFC.String(example.Query) + " " + norm.NFC.String(example.Text) {
	case "s Maß", "й Зайка", "! ！":
		return true
	case "小龙 李小龙":
		return !people
	}
	return false
}

// Each example is filed once as a file name and once as extracted content.
func checkMatchExamplesInDocuments(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	s := newStore(t)
	var named, bodies []int64
	for i, example := range textmatchtest.Examples() {
		name := fmt.Sprintf("%03d %s", i, example.Text)
		node := mustFile(t, s, s.RootID(), name, testSHA256([]byte(name)), 1, "text/plain")
		named = append(named, node.ID)
		body := fmt.Sprintf("body-%03d.bin", i)
		node = mustFile(t, s, s.RootID(), body, testSHA256([]byte(body)), 1, "text/plain")
		require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: node.BlobHash,
			Extractor: "synthetic", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: example.Text}))
		bodies = append(bodies, node.ID)
	}
	for i, example := range textmatchtest.Examples() {
		if outsideWordSearch(example, false) {
			continue
		}
		hits, truncated, err := s.SearchPage(t.Context(), example.Query, 1000)
		require.NoError(t, err)
		require.False(t, truncated)
		found := make([]int64, len(hits))
		for j, hit := range hits {
			found[j] = hit.Node.ID
		}
		assert.Equal(t, example.Match, slices.Contains(found, named[i]), "file name: %+q in %+q", example.Query, example.Text)
		assert.Equal(t, example.Match, slices.Contains(found, bodies[i]), "content: %+q in %+q", example.Query, example.Text)
	}
}

func checkMatchExamplesInPeople(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	s := newStore(t)
	examples := textmatchtest.Examples()
	ids := make([]string, len(examples))
	for i, example := range examples {
		person, err := s.CreatePerson(t.Context(), example.Text, "operator")
		require.NoError(t, err)
		ids[i] = person.PersonID
	}
	for i, example := range examples {
		if outsideWordSearch(example, true) {
			continue
		}
		people, _, err := s.PeopleByDisplayName(t.Context(), example.Query, "", "", 250, false, peoplestore.PeopleSearchOptions{})
		require.NoError(t, err)
		found := slices.ContainsFunc(people, func(person peoplestore.PersonSearchResult) bool { return person.PersonID == ids[i] })
		assert.Equal(t, example.Match, found, "%+q in %+q", example.Query, example.Text)
	}
}

// PostgreSQL can't fold a name holding NUL, so both databases match its exact
// letters.
func checkPersonNamesWithNULMatchExactly(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	s := newStore(t)
	person, err := s.CreatePerson(t.Context(), "Zoë\x00Müller", "operator")
	require.NoError(t, err)
	for query, want := range map[string]int{
		"zoë": 1, "müller": 1, "zoë\x00mü": 1, "zoe": 0, "muller": 0, "zoe\x00mu": 0,
	} {
		people, _, err := s.PeopleByDisplayName(t.Context(), query, "", "", 10, false, peoplestore.PeopleSearchOptions{})
		require.NoError(t, err)
		assert.Len(t, people, want, "%+q", query)
	}
	resolver := querystore.QueryResolver{Q: s.DB, Postgres: s.PostgresSchema != ""}
	ref, err := resolver.Resolve(t.Context(), query.ReferencePerson, "ZOË\x00MÜLLER", false)
	require.NoError(t, err)
	assert.Equal(t, person.PersonID, ref.Dependency.ID)
	_, err = resolver.Resolve(t.Context(), query.ReferencePerson, "Zoe\x00Muller", false)
	require.ErrorIs(t, err, query.ErrUnknownReference)
}

// person: takes the exact name first, then any one name equal under the
// matching rule.
func checkPersonFilterFollowsMatchRule(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	s := newStore(t)
	create := func(name string) string {
		person, err := s.CreatePerson(t.Context(), name, "operator")
		require.NoError(t, err)
		return person.PersonID
	}
	anna, plain, accented := create("Anna Müller"), create("Rene"), create("René")
	resolve := func(name string) (string, error) {
		ref, err := querystore.QueryResolver{Q: s.DB, Postgres: s.PostgresSchema != ""}.Resolve(t.Context(), query.ReferencePerson, name, false)
		return ref.Dependency.ID, err
	}
	for name, want := range map[string]string{
		"Anna Muller": anna, "ANNA MÜLLER": anna, "Rene": plain, "rené": accented,
	} {
		id, err := resolve(name)
		require.NoError(t, err, name)
		assert.Equal(t, want, id, name)
	}
	_, err := resolve("Rêne")
	require.ErrorContains(t, err, "use a person ID")
	for _, name := range []string{"Anna", "Muller"} {
		_, err = resolve(name)
		require.ErrorIs(t, err, query.ErrUnknownReference, name)
	}
}

func TestSearchExcerptsShowOriginalLetters(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	node := mustFile(t, s, s.RootID(), "Übersicht.txt", testSHA256([]byte("excerpt")), 1, "text/plain")
	record := func(version int64, text string) {
		require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: node.BlobHash,
			Extractor: "synthetic", ExtractorVersion: version, Status: processingstore.ExtractionOK, Text: text}))
	}
	excerpt := func(query string) string {
		hits, _, err := s.SearchExplainedLexicalCandidates(t.Context(), query, 10, querystore.SearchOptions{}, true)
		require.NoError(t, err)
		if len(hits) == 0 {
			return ""
		}
		return hits[0].Excerpt
	}
	found := func(query string) int {
		hits, _, err := s.SearchPage(t.Context(), query, 10)
		require.NoError(t, err)
		return len(hits)
	}
	record(1, "Frau Müller, Straße 4: ОТЧЁТ")
	for _, query := range []string{"muller", "strasse", "отчет"} {
		assert.Equal(t, "Frau Müller, Straße 4: ОТЧЁТ", excerpt(query), query)
	}

	record(2, "Řehoř wrote this")
	assert.Zero(t, found("muller"), "replaced text leaves no old terms")
	assert.Equal(t, 1, found("rehor"))
	current, err := s.NodeByID(t.Context(), node.ID)
	require.NoError(t, err)
	_, _, err = s.Move(t.Context(), node.ID, s.RootID(), "Ångström.txt", current.Revision)
	require.NoError(t, err)
	assert.Zero(t, found("ubersicht"), "a renamed file leaves no old terms")
	assert.Equal(t, 1, found("angstrom"))
	record(3, "")
	assert.Zero(t, found("rehor"))
	for _, table := range []string{"content_fts", "nodes_fts", "rendition_lexical_fts"} {
		// rank=0 checks the index against itself; the stored text keeps its accents.
		mustExec(t, s.DB, `INSERT INTO `+table+`(`+table+`,rank) VALUES('integrity-check',0)`)
	}
}

// Folding drops these marks, but the excerpt is cut from the original text, so
// the index and snippet() must split both into the same words.
func TestSearchExcerptsFindTheWordAfterMarkedLetters(t *testing.T) {
	t.Parallel()
	for name, word := range map[string]string{
		"decomposed Greek":       norm.NFD.String("τοῦτο"),
		"underlined letters":     "a\u0332b\u0332",
		"Arabic mark on a Latin": "x\u064eb",
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			text := strings.Repeat(word+" ", 40) + "zebra" + strings.Repeat(" filler", 40)
			excerpt := func() string {
				hits, _, err := s.SearchExplainedLexicalCandidates(t.Context(), "zebra", 10, querystore.SearchOptions{}, true)
				require.NoError(t, err)
				require.Len(t, hits, 1)
				return hits[0].Excerpt
			}

			node := mustFile(t, s, s.RootID(), "extracted.txt", testSHA256([]byte("extracted")), 1, "text/plain")
			require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: node.BlobHash,
				Extractor: "synthetic", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: text}))
			assert.Contains(t, excerpt(), "zebra", "extracted text")

			// A published rendition replaces extracted text in search.
			s = newTestStore(t)
			publishRenditionText(t, s, text)
			assert.Contains(t, excerpt(), "zebra", "rendition text")
		})
	}
}

// publishRenditionText publishes a searchable rendition of a new PDF.
func publishRenditionText(t *testing.T, s *Store, text string) corestore.Node {
	t.Helper()
	seedRenditionCatalogVersions(t, s)
	node, err := s.CreateFile(t.Context(), s.RootID(), "rendition.pdf", catalogSourceHash, 20, "application/pdf")
	require.NoError(t, err)
	profile := catalogProcessingProfile(t, false)
	build := lexicalSearchBuild(s, profile, catalogBuildID, text)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	generation, err := s.StageLexicalGeneration(t.Context(), hashVectorIndexTest("marked-letters"))
	require.NoError(t, err)
	attachment := processingstore.RenditionAttachmentRecord{ID: catalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: node.CurrentVersionID, BuildID: build.ID, Profile: profile, AttachedAt: embeddingCatalogTime}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(t.Context(), attachment, corestore.RenditionHeadRecord{
		ContentVersionID: node.CurrentVersionID, ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: attachment.ID, PublishedAt: embeddingCatalogTime}, generation.ID))
	return node
}

// A mark the rule keeps stays part of its word in every full-text index, and
// photo text is found without the marks the rule drops.
func TestSearchKeepsTheRulesMarks(t *testing.T) {
	t.Parallel()
	for _, dc := range walkTestDrivers() {
		for name, tc := range map[string]struct{ word, other string }{
			"stressed Cyrillic": {"за\u0301мок", "замок"},
			"pointed Hebrew":    {"ש\u05c1", "ש\u05c2"},
			"vowelled Arabic":   {"ك\u064eت\u064eب\u064e", "ك ت ب"},
		} {
			t.Run(dc.name+"/"+name, func(t *testing.T) {
				s := newTestStoreWithDriver(t, dc.driver)
				named := mustFile(t, s, s.RootID(), tc.word+".txt", testSHA256([]byte("named")), 1, "text/plain")
				body := mustFile(t, s, s.RootID(), "body.bin", testSHA256([]byte("body")), 1, "text/plain")
				require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: body.BlobHash,
					Extractor: "synthetic", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: tc.word}))

				authored := albumAsset(t, s, "one.jpg")
				_, err := editPhotoAuthored(t.Context(), s, []photostore.PhotoAuthoredTarget{{FileID: authored.Files[0].ID,
					Revision: authored.Files[0].Revision, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("Frau Müller " + tc.word)}}})
				require.NoError(t, err)
				tagged := albumAsset(t, s, "two.jpg")
				tag, err := s.CreateTag(t.Context(), "Øresund "+tc.word)
				require.NoError(t, err)
				node := mustNode(t, s, tagged.Files[0].NodeID)
				mustAssignTag(t, s, tag.ID, node.ID, node.Revision)
				suggested := albumAsset(t, s, "three.jpg")
				// A suggestion without tags passes NULL to the index trigger.
				putPhotoSuggestion(t, s, suggested, document.PhotoDescription{Caption: "ОТЧЁТ " + tc.word})
				camera := albumAsset(t, s, "four.jpg")
				browsePhotoMetadata(t, s, mustNode(t, s, camera.Files[0].NodeID), "camera",
					photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString("Łódź Optics "+tc.word)))

				documents := func(query string) []int64 {
					hits, _, err := s.SearchPage(t.Context(), query, 100)
					require.NoError(t, err)
					ids := []int64{}
					for _, hit := range hits {
						ids = append(ids, hit.Node.ID)
					}
					return ids
				}
				assert.Subset(t, documents(tc.word), []int64{named.ID, body.ID}, "name and extracted text")
				assert.Empty(t, documents(tc.other), "name and extracted text")

				photos := func(query string) []string {
					page := mustBrowse(t, s, photostore.PhotoBrowseRequest{Query: snapshotTestQuery(t,
						`{"syntax":"simple","text":"`+query+`","sort":{"field":"name","direction":"asc"}}`)}, nil)
					ids := []string{}
					for _, item := range page.Items {
						ids = append(ids, item.AssetID)
					}
					return ids
				}
				assert.ElementsMatch(t, []string{authored.ID, tagged.ID, suggested.ID, camera.ID}, photos(tc.word))
				assert.Empty(t, photos(tc.other))
				for query, want := range map[string]string{
					"muller": authored.ID, "oresund": tagged.ID, "отчет": suggested.ID, "lodz": camera.ID,
				} {
					assert.Equal(t, []string{want}, photos(query), query)
				}

				// A published rendition replaces extracted text in search.
				rendition := publishRenditionText(t, s, tc.word)
				assert.Contains(t, documents(tc.word), rendition.ID, "rendition text")
				assert.Empty(t, documents(tc.other), "rendition text")
			})
		}
	}
}

func TestUpgradeFromSchemaV53FoldsExistingText(t *testing.T) {
	t.Parallel()
	for _, driver := range v090UpgradeDrivers() {
		t.Run(driver.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "docbank.db")
			db, legacy := newReleasedFixtureStore(t, path, driver.driver, schemaNightlyV53SQL, 53)
			// The released index finds neither of these by its plain spelling.
			named := createReleasedFixtureFile(t, legacy, "Straße.txt", testSHA256([]byte("named")), 1, "text/plain")
			body := createReleasedFixtureFile(t, legacy, "body.bin", testSHA256([]byte("body")), 1, "text/plain")
			mustExec(t, db, `INSERT INTO extracted_text(blob_hash,extractor,extractor_version,status,attempts,text,extracted_at)
				VALUES(?,?,?,'ok',1,'ОТЧЁТ',?)`, body.BlobHash, processingstore.LegacyPlainTextExtractor, processingstore.LegacyPlainTextExtractorVersion,
				corestore.NowRFC3339())
			mustExec(t, db, `INSERT INTO content_fts(rowid,blob_hash,extractor,text)
				SELECT rowid,blob_hash,extractor,text FROM extracted_text WHERE blob_hash=?`, body.BlobHash)
			require.NoError(t, db.Close())

			s, err := Open(t.Context(), path, driver.driver)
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

// The full-text indexes store Fold's output, so a kit, x/text or Go update that
// changes it needs new SQLite and PostgreSQL schema versions that rebuild them.
// Bump both, then record the new hash here.
func TestMatchRuleIsUnchangedSinceIndexesWereBuilt(t *testing.T) {
	t.Parallel()
	hash := sha256.New()
	for r := rune(0); r <= utf8.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		// The accented and base-letter forms show which marks the rule drops.
		for _, text := range []string{string(r), "a" + string(r), "α" + string(r), "е" + string(r)} {
			_, _ = hash.Write([]byte(textmatch.Fold(text)))
			_, _ = hash.Write([]byte{0})
		}
	}
	assert.Equal(t, "9135bf44d2eccd5ad60aed72d13061339542fb51d7c9a74c40db975017b66437", hex.EncodeToString(hash.Sum(nil)))
}
