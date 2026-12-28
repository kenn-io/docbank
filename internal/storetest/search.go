package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func LexicalSearchBuild(
	s *store.Store, profile processingstore.ProcessingProfileRecord, buildID, text string,
) processingstore.RenditionBuildRecord {
	build := CatalogRenditionBuild(s, profile)
	build.ID = buildID
	build.LexicalSegments[0].Text = text
	build.LexicalSegments[0].CharEnd = len([]rune(text))
	build.LexicalSegments[0].Checksum = TestSHA256([]byte(text))
	return build
}

func LexicalSearchReplacementBuild(
	t *testing.T, s *store.Store, profile processingstore.ProcessingProfileRecord, buildID, text string,
) (processingstore.RenditionBuildRecord, string) {
	t.Helper()
	sourceHash := FakeHash(buildID[:2] + "d8")
	node, err := s.CreateFile(
		t.Context(), s.RootID(), "replacement-"+buildID[:8]+".pdf",
		sourceHash, 7, "application/pdf",
	)
	require.NoError(t, err)
	build := LexicalSearchBuild(s, profile, buildID, text)
	build.SourceSHA256 = sourceHash
	return build, node.CurrentVersionID
}
