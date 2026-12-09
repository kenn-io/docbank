package store

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
)

// photoTextMatchSets lists the assets matched by the set-based text match and
// by the per-photo predicate it replaces.
func photoTextMatchSets(t *testing.T, s *Store, text, generation string, hidden bool) (fast, generic []string, ok bool) {
	t.Helper()
	ctx := t.Context()
	value := snapshotTestQuery(t, fmt.Sprintf(`{"text":%q}`, text))
	resolved, err := (queryCompiler{photoDisplayMetadata: true, photoMetadataSet: true, photoHidden: hidden}).compile(ctx, value, queryResolver{q: s.db})
	require.NoError(t, err)
	from := photoJoins(photoBrowseScopeFrom, false)
	where := ` WHERE ` + photoBrowseLiveDisplay + ` AND ` + photoVisibilityPredicate(hidden)
	list := func(statement string, args []any) []string {
		rows, err := s.db.QueryContext(ctx, statement, args...)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		var ids []string
		for rows.Next() {
			var id string
			require.NoError(t, rows.Scan(&id))
			ids = append(ids, id)
		}
		require.NoError(t, rows.Err())
		return ids
	}
	match, err := photoBrowseMatch(resolved, generation, CoverageSelection{})
	require.NoError(t, err)
	generic = list(`SELECT a.asset_id FROM `+from+where+` AND `+match.sql+` ORDER BY 1`, match.args)
	cte, statement, args, ok, err := photoTextMatchPopulation(ctx, s.db, resolved, value, hidden, generation, CoverageSelection{}, from, where)
	require.NoError(t, err)
	if !ok {
		return nil, generic, false
	}
	fast = list(`WITH `+cte+`,m AS MATERIALIZED (`+statement+`) SELECT asset_id FROM m ORDER BY 1`, args)
	return fast, generic, true
}

func TestPhotoTextMatchEqualsPerPhotoPredicate(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	// One photo per branch of the text predicate, each matched only by it.
	browsePhotoNode(t, s, "zebra-name.jpg", browseHash("name"), "image/jpeg")
	meta := browsePhotoNode(t, s, "meta.jpg", browseHash("meta"), "image/jpeg")
	browsePhotoMetadata(t, s, meta, "meta", photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Zebracam")))
	tagged := browsePhotoNode(t, s, "tagged.jpg", browseHash("tagged"), "image/jpeg")
	tag, err := s.CreateTag(ctx, "zebra")
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, tag.ID, tagged.ID, UnconditionalRev)
	require.NoError(t, err)
	content := browsePhotoNode(t, s, "content.jpg", browseHash("content"), "image/jpeg")
	seedCompiledLegacyText(t, s, content, "zebra")
	suggested := albumAsset(t, s, "suggested.jpg")
	putPhotoSuggestion(t, s, suggested, document.PhotoDescription{Caption: "zebra"})
	// The caption sits on the raw sibling while the JPEG is displayed, and a second
	// pair keeps its match on a sibling that is then trashed.
	pair := authoredPair(t, s)
	var raw PhotoFile
	for _, file := range pair.Files {
		if file.ID != *pair.DisplayFileID {
			raw = file
		}
	}
	_, err = editPhotoAuthored(ctx, s, []PhotoAuthoredTarget{{FileID: raw.ID, Revision: raw.Revision, Patch: PhotoAuthoredPatch{Caption: new("zebra crossing")}}})
	require.NoError(t, err)
	// Photos nothing matches, and one whose only match is trashed.
	browsePhotoNode(t, s, "plain.jpg", browseHash("plain"), "image/jpeg")
	gone := browsePhotoNode(t, s, "zebra-gone.jpg", browseHash("gone"), "image/jpeg")
	_, _, err = s.Trash(ctx, gone.ID, UnconditionalRev)
	require.NoError(t, err)
	// A rendition text match under a selected lexical generation.
	rendered, err := s.CreateFile(ctx, s.RootID(), "rendered.jpg", catalogSourceHash, 20, "image/jpeg")
	require.NoError(t, err)
	seedRenditionCatalogArtifactBlobs(t, s)
	profile := catalogProcessingProfile(t, false)
	build := lexicalSearchBuild(s, profile, catalogBuildID, "zebra rendition")
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	attachment := RenditionAttachmentRecord{ID: catalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: rendered.CurrentVersionID, BuildID: build.ID, Profile: profile, AttachedAt: embeddingCatalogTime}
	require.NoError(t, publishAttachmentForTest(t, s, attachment))
	generations := []string{""}
	require.NoError(t, s.withLexicalGenerationRead(ctx, func(_ metadataQuerier, generation LexicalGeneration) error {
		generations = append(generations, generation.ID)
		return nil
	}))
	require.Len(t, generations, 2)
	require.NotEmpty(t, generations[1])
	for _, generation := range generations {
		for _, text := range []string{"zebra", "Zebra", "zeb", "zebra crossing", "zebra rendition", "plain", "absent", "meta"} {
			for _, hidden := range []bool{false, true} {
				fast, generic, ok := photoTextMatchSets(t, s, text, generation, hidden)
				require.True(t, ok, text)
				require.Equal(t, generic, fast, "generation %q text %q hidden %t", generation, text, hidden)
			}
		}
	}
	// Every branch finds a photo of its own, so none is dead code; the trashed
	// photo never matches, and a selected generation swaps the retained content
	// match for the rendition match.
	for i, generation := range generations {
		fast, _, _ := photoTextMatchSets(t, s, "zebra", generation, false)
		require.Len(t, fast, 6, "generation %q", generations[i])
	}
}
