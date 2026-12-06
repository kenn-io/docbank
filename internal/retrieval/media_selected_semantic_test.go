package retrieval

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSelectedMediaFusionKeepsBuildIdentity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		first, second string
	}{
		{"distinct builds", "build-a", "build-b"},
		{"reverse order", "build-z", "build-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			one := Candidate{Document: DocumentIdentity{VaultID: "vault", NodeID: 1, ContentVersionID: "content", BuildID: tc.first}, Lane: LaneLexical, Rank: 1, Evidence: []EvidenceReference{{Kind: "rendition_segment", BuildID: tc.first}}}
			two := Candidate{Document: DocumentIdentity{VaultID: "vault", NodeID: 1, ContentVersionID: "content", BuildID: tc.second}, Lane: LaneSemantic, Rank: 1, VectorSpaceID: "space", Evidence: []EvidenceReference{{Kind: "embedding", BuildID: tc.second, VectorSpaceID: "space"}}}
			results, _, err := FuseReciprocalRank([]Candidate{one}, []Candidate{two}, 2)
			require.NoError(t, err)
			require.Len(t, results, 2)
			require.ElementsMatch(t, []string{tc.first, tc.second}, []string{results[0].Document.BuildID, results[1].Document.BuildID})
			for _, result := range results {
				require.Len(t, result.Evidence, 1)
				require.Equal(t, result.Document.BuildID, result.Evidence[0].BuildID)
			}
		})
	}
}
